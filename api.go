package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	countCap = 100_000 // filtered counts stop here
	sqlCap   = 1_000   // rows shown by the SQL editor
)

type API struct {
	db    *DB
	write bool
}

func newAPI(db *DB, write bool, static fs.FS) http.Handler {
	a := &API{db: db, write: write}
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(static))
	mux.HandleFunc("GET /api/info", a.json(a.info))
	mux.HandleFunc("GET /api/tree", a.json(a.tree))
	mux.HandleFunc("GET /api/rows", a.json(a.rows))
	mux.HandleFunc("GET /api/row", a.json(a.row))
	mux.HandleFunc("GET /api/structure", a.json(a.structure))
	mux.HandleFunc("GET /api/diagram", a.json(a.diagram))
	mux.HandleFunc("GET /api/definition", a.json(a.definition))
	mux.HandleFunc("GET /api/export", a.export)
	mux.HandleFunc("POST /api/query", a.json(a.query))
	mux.HandleFunc("POST /api/change", a.json(a.change))
	return mux
}

func (a *API) json(fn func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, err := fn(r)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			msg := err.Error()
			var pg *pgconn.PgError
			if errors.As(err, &pg) {
				msg = strings.Replace(msg, pg.Error(), pg.Message, 1)
				if pg.Detail != "" {
					msg += "\n" + pg.Detail
				}
				if pg.Hint != "" {
					msg += "\nHint: " + pg.Hint
				}
			}
			w.WriteHeader(http.StatusBadRequest)
			out = map[string]string{"error": msg}
		}
		json.NewEncoder(w).Encode(out)
	}
}

func (a *API) dbName(r *http.Request) string {
	if n := r.URL.Query().Get("db"); n != "" {
		return n
	}
	return a.db.name
}

func relation(r *http.Request) string {
	q := r.URL.Query()
	return pgx.Identifier{q.Get("schema"), q.Get("table")}.Sanitize()
}

func ident(name string) string { return pgx.Identifier{name}.Sanitize() }

func (a *API) info(r *http.Request) (any, error) {
	raw, err := a.db.jsonQuery(r.Context(), a.db.name, sqlInfo)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	out["current"] = a.db.name
	out["host"] = a.db.base.ConnConfig.Host
	out["write"] = a.write
	return out, nil
}

func (a *API) tree(r *http.Request) (any, error) {
	return a.db.jsonQuery(r.Context(), a.dbName(r), sqlTree)
}

func (a *API) structure(r *http.Request) (any, error) {
	return a.db.jsonQuery(r.Context(), a.dbName(r), sqlStructure, relation(r))
}

func (a *API) diagram(r *http.Request) (any, error) {
	return a.db.jsonQuery(r.Context(), a.dbName(r), sqlDiagram, r.URL.Query().Get("schema"))
}

func (a *API) definition(r *http.Request) (any, error) {
	q := r.URL.Query()
	switch q.Get("kind") {
	case "function":
		return a.db.jsonQuery(r.Context(), a.dbName(r), sqlFunctionDef, q.Get("oid"))
	case "type":
		return a.db.jsonQuery(r.Context(), a.dbName(r), sqlTypeDef, q.Get("oid"))
	default:
		return a.db.jsonQuery(r.Context(), a.dbName(r), sqlViewDef, relation(r))
	}
}

// meta is what is needed to build safe queries against one relation.
type meta struct {
	columns []string
	pk      []string
	kind    string
	est     int64
}

func loadMeta(ctx context.Context, tx pgx.Tx, rel string) (m meta, err error) {
	err = tx.QueryRow(ctx, `
select (select array_agg(attname::text order by attnum) from pg_attribute where attrelid = c.oid and attnum > 0 and not attisdropped),
       coalesce((select array_agg(a.attname::text order by k.ord) from pg_index i,
                   unnest(i.indkey::int2[]) with ordinality k(n, ord), pg_attribute a
                  where i.indrelid = c.oid and i.indisprimary and a.attrelid = c.oid and a.attnum = k.n), '{}'),
       c.relkind::text, c.reltuples::bigint
  from pg_class c where c.oid = $1::text::regclass`, rel).Scan(&m.columns, &m.pk, &m.kind, &m.est)
	return m, err
}

type filter struct {
	Column string `json:"column"`
	Op     string `json:"op"`
	Value  string `json:"value"`
}

var operators = map[string]string{
	"=": "=", "!=": "<>", "<": "<", ">": ">", "<=": "<=", ">=": ">=",
	"like": "like", "ilike": "ilike", "is null": "is null", "is not null": "is not null",
}

// clauses builds WHERE and ORDER BY from the request. Column names are checked
// against the catalog and values are always bound parameters.
func clauses(r *http.Request, m meta) (where, order string, args []any, err error) {
	q := r.URL.Query()
	var conds []string
	var filters []filter
	if f := q.Get("filters"); f != "" {
		if err = json.Unmarshal([]byte(f), &filters); err != nil {
			return
		}
	}
	for _, f := range filters {
		op := operators[f.Op]
		if op == "" || !slices.Contains(m.columns, f.Column) {
			err = fmt.Errorf("bad filter on %q", f.Column)
			return
		}
		col := ident(f.Column)
		switch {
		case strings.HasPrefix(op, "is "):
			conds = append(conds, col+" "+op)
		default:
			args = append(args, f.Value)
			if strings.HasSuffix(op, "like") {
				col += "::text"
			}
			conds = append(conds, fmt.Sprintf("%s %s $%d", col, op, len(args)))
		}
	}
	if s := q.Get("search"); s != "" {
		var any []string
		args = append(args, "%"+strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)+"%")
		for _, c := range m.columns {
			any = append(any, fmt.Sprintf("%s::text ilike $%d", ident(c), len(args)))
		}
		conds = append(conds, "("+strings.Join(any, " or ")+")")
	}
	if len(conds) > 0 {
		where = " where " + strings.Join(conds, " and ")
	}

	// A stable default order keeps pages from shuffling.
	var by []string
	if s := q.Get("sort"); s != "" && slices.Contains(m.columns, s) {
		dir := " asc"
		if q.Get("dir") == "desc" {
			dir = " desc"
		}
		by = append(by, ident(s)+dir)
	}
	for _, c := range m.pk {
		if c != q.Get("sort") {
			by = append(by, ident(c))
		}
	}
	if len(by) > 0 {
		order = " order by " + strings.Join(by, ", ")
	}
	return
}

func (a *API) rows(r *http.Request) (any, error) {
	ctx, name, rel := r.Context(), a.dbName(r), relation(r)
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	offset = max(offset, 0)
	start := time.Now()

	var out map[string]any
	err := a.db.tx(ctx, name, false, func(tx pgx.Tx) error {
		m, err := loadMeta(ctx, tx, rel)
		if err != nil {
			return err
		}
		where, order, args, err := clauses(r, m)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx,
			fmt.Sprintf("select * from %s%s%s limit %d offset %d", rel, where, order, limit, offset),
			append([]any{textResults}, args...)...)
		if err != nil {
			return err
		}
		res, oids, err := collect(rows, limit, cellLimit)
		if err != nil {
			return err
		}
		if err := a.db.nameTypes(ctx, tx, name, res, oids); err != nil {
			return err
		}

		// Large tables use the planner's estimate; an exact count would scan
		// the whole table on every page.
		total, exact := m.est, false
		if where != "" || m.est <= countCap {
			err := tx.QueryRow(ctx,
				fmt.Sprintf("select count(*) from (select 1 from %s%s limit %d) s", rel, where, countCap+1),
				args...).Scan(&total)
			if err != nil {
				return err
			}
			exact = total <= countCap
		}
		out = map[string]any{
			"columns": res.Columns, "rows": res.Rows, "pk": m.pk, "kind": m.kind,
			"total": total, "exact": exact, "offset": offset, "limit": limit,
		}
		return nil
	})
	if err == nil {
		out["ms"] = time.Since(start).Milliseconds()
	}
	return out, err
}

// keyWhere matches exactly one row by primary key.
func keyWhere(m meta, key map[string]*string, args []any) (string, []any, error) {
	if len(m.pk) == 0 {
		return "", nil, errors.New("this table has no primary key, so a single row cannot be identified")
	}
	var conds []string
	for _, c := range m.pk {
		v := key[c]
		if v == nil {
			return "", nil, fmt.Errorf("missing key column %q", c)
		}
		args = append(args, *v)
		conds = append(conds, fmt.Sprintf("%s = $%d", ident(c), len(args)))
	}
	return " where " + strings.Join(conds, " and "), args, nil
}

// row returns one row with untruncated values.
func (a *API) row(r *http.Request) (any, error) {
	ctx, name, rel := r.Context(), a.dbName(r), relation(r)
	var key map[string]*string
	if err := json.Unmarshal([]byte(r.URL.Query().Get("key")), &key); err != nil {
		return nil, err
	}
	var res *Result
	err := a.db.tx(ctx, name, false, func(tx pgx.Tx) error {
		m, err := loadMeta(ctx, tx, rel)
		if err != nil {
			return err
		}
		where, args, err := keyWhere(m, key, nil)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, "select * from "+rel+where, append([]any{textResults}, args...)...)
		if err != nil {
			return err
		}
		res, _, err = collect(rows, 1, 0)
		if err == nil && len(res.Rows) == 0 {
			err = errors.New("row not found")
		}
		return err
	})
	return res, err
}

func readBody(r *http.Request, v any) error {
	if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/json" {
		return errors.New("expected a JSON body")
	}
	return json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(v)
}

type rowChange struct {
	Action string
	Key    map[string]*string
	Values map[string]*string // nil = NULL; absent = default
}

// change applies a batch of edits in one transaction: all are saved, or none.
func (a *API) change(r *http.Request) (any, error) {
	if !a.write {
		return nil, errors.New("read-only mode: restart pgpeek without --read-only to change data")
	}
	var req struct {
		DB, Schema, Table string
		Changes           []rowChange
	}
	if err := readBody(r, &req); err != nil {
		return nil, err
	}
	ctx := r.Context()
	rel := pgx.Identifier{req.Schema, req.Table}.Sanitize()
	err := a.db.tx(ctx, req.DB, true, func(tx pgx.Tx) error {
		m, err := loadMeta(ctx, tx, rel)
		if err != nil {
			return err
		}
		for _, c := range req.Changes {
			if err := apply(ctx, tx, rel, m, c); err != nil {
				return fmt.Errorf("could not %s row, nothing was saved: %w", c.Action, err)
			}
		}
		return nil
	})
	return map[string]bool{"ok": err == nil}, err
}

func apply(ctx context.Context, tx pgx.Tx, rel string, m meta, c rowChange) error {
	var cols, marks, sets []string
	var args []any
	for _, name := range m.columns {
		v, ok := c.Values[name]
		if !ok {
			continue
		}
		args = append(args, v)
		cols = append(cols, ident(name))
		marks = append(marks, fmt.Sprintf("$%d", len(args)))
		sets = append(sets, fmt.Sprintf("%s = $%d", ident(name), len(args)))
	}
	var sql, where string
	var err error
	switch c.Action {
	case "insert":
		sql = "insert into " + rel + " default values"
		if len(cols) > 0 {
			sql = fmt.Sprintf("insert into %s (%s) values (%s)", rel, strings.Join(cols, ", "), strings.Join(marks, ", "))
		}
	case "update":
		if len(sets) == 0 {
			return nil
		}
		if where, args, err = keyWhere(m, c.Key, args); err != nil {
			return err
		}
		sql = "update " + rel + " set " + strings.Join(sets, ", ") + where
	case "delete":
		if where, args, err = keyWhere(m, c.Key, nil); err != nil {
			return err
		}
		sql = "delete from " + rel + where
	default:
		return errors.New("unknown action")
	}
	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("expected to change 1 row, would change %d", tag.RowsAffected())
	}
	return nil
}

// query runs SQL from the editor. Read-only mode sends one statement inside a
// read-only transaction. Write mode runs the script as psql would.
func (a *API) query(r *http.Request) (any, error) {
	var req struct {
		DB, SQL  string
		ReadOnly bool
	}
	if err := readBody(r, &req); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(r.Context(), a.db.timeout+5*time.Second)
	defer cancel()
	p, err := a.db.pool(ctx, req.DB)
	if err != nil {
		return nil, err
	}
	conn, err := p.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	// The user's SQL may change session settings, so never reuse the connection.
	raw := conn.Hijack()
	defer raw.Close(context.Background())

	setup := fmt.Sprintf("set statement_timeout = %d", a.db.timeout.Milliseconds())
	if _, err := raw.Exec(ctx, setup); err != nil {
		return nil, err
	}
	start := time.Now()
	var res *Result
	var oids []uint32

	if a.write && !req.ReadOnly {
		mrr := raw.PgConn().Exec(ctx, req.SQL)
		for mrr.NextResult() {
			rr := mrr.ResultReader()
			cur := &Result{Rows: [][]any{}}
			var ids []uint32
			for _, f := range rr.FieldDescriptions() {
				cur.Columns = append(cur.Columns, Column{Name: f.Name})
				ids = append(ids, f.DataTypeOID)
			}
			for rr.NextRow() {
				if len(cur.Rows) == sqlCap {
					cur.Truncated = true
					continue // drain, so the whole script still runs
				}
				row := make([]any, len(rr.Values()))
				for i, v := range rr.Values() {
					row[i] = clip(v, cellLimit*10)
				}
				cur.Rows = append(cur.Rows, row)
			}
			tag, err := rr.Close()
			if err != nil {
				break
			}
			cur.Command = tag.String()
			res, oids = cur, ids
		}
		if err := mrr.Close(); err != nil {
			return nil, err
		}
		if res == nil {
			res = &Result{Rows: [][]any{}}
		}
	} else {
		tx, err := raw.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback(context.Background())
		rows, err := tx.Query(ctx, req.SQL, textResults)
		if err != nil {
			return nil, err
		}
		if res, oids, err = collect(rows, sqlCap, cellLimit*10); err != nil {
			return nil, err
		}
	}
	ms := time.Since(start).Milliseconds()

	if len(oids) > 0 {
		if err := a.db.tx(ctx, req.DB, false, func(tx pgx.Tx) error {
			return a.db.nameTypes(ctx, tx, req.DB, res, oids)
		}); err != nil {
			return nil, err
		}
	}
	return map[string]any{
		"columns": res.Columns, "rows": res.Rows, "command": res.Command,
		"truncated": res.Truncated, "ms": ms,
	}, nil
}

// export streams the whole (filtered) relation as CSV or JSON.
func (a *API) export(w http.ResponseWriter, r *http.Request) {
	ctx, name, rel := r.Context(), a.dbName(r), relation(r)
	q := r.URL.Query()
	asJSON := q.Get("format") == "json"
	started := false

	err := a.db.tx(ctx, name, false, func(tx pgx.Tx) error {
		// Exports may legitimately run long.
		if _, err := tx.Exec(ctx, "set local statement_timeout = 0"); err != nil {
			return err
		}
		m, err := loadMeta(ctx, tx, rel)
		if err != nil {
			return err
		}
		where, order, args, err := clauses(r, m)
		if err != nil {
			return err
		}
		sql := "select * from " + rel + where + order
		if asJSON {
			sql = "select row_to_json(x) from (" + sql + ") x"
		}
		rows, err := tx.Query(ctx, sql, append([]any{textResults}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()

		ext, ct := "csv", "text/csv; charset=utf-8"
		if asJSON {
			ext, ct = "json", "application/json"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Disposition",
			mime.FormatMediaType("attachment", map[string]string{"filename": q.Get("table") + "." + ext}))
		started = true

		if asJSON {
			io.WriteString(w, "[")
			for i := 0; rows.Next(); i++ {
				if i > 0 {
					io.WriteString(w, ",\n")
				}
				w.Write(rows.RawValues()[0])
			}
			if rows.Err() == nil {
				io.WriteString(w, "]\n")
			}
		} else {
			cw := csv.NewWriter(w)
			cw.Write(m.columns)
			rec := make([]string, len(m.columns))
			for rows.Next() {
				for i, v := range rows.RawValues() {
					rec[i] = string(v)
				}
				if err := cw.Write(rec); err != nil {
					return err
				}
			}
			cw.Flush()
		}
		return rows.Err()
	})
	if err != nil {
		if started {
			panic(http.ErrAbortHandler) // make the download fail visibly
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}
