package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
	mux.HandleFunc("GET /api/structure", a.json(a.structure))
	mux.HandleFunc("GET /api/definition", a.json(a.definition))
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
