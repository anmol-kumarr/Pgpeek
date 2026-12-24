package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// postgres holds one small connection pool per database on the server.
type postgres struct {
	base    *pgxpool.Config
	name    string // database named in the URL
	timeout time.Duration

	mu    sync.Mutex
	pools map[string]*pgxpool.Pool
	types map[string]map[uint32]string
}

func openPostgres(ctx context.Context, url string, timeout time.Duration) (*postgres, error) {
	// Neon hands out sslmode=require, which alone would not check the server's
	// certificate. Neon's certificates are publicly trusted, so verify them.
	url = strings.Replace(url, "sslmode=require", "sslmode=verify-full", 1)
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		if !strings.Contains(url, "://") { // the error could repeat part of the password
			return nil, errors.New("the connection settings could not be read; check them, and put a value with spaces in single quotes")
		}
		return nil, err
	}
	cfg.MaxConns = 4
	cfg.MinConns = 0
	cfg.MaxConnIdleTime = time.Minute // lets Neon scale to zero
	// No named prepared statements, so pooled (PgBouncer) endpoints work.
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec

	d := &postgres{
		base:    cfg,
		name:    cfg.ConnConfig.Database,
		timeout: timeout,
		pools:   map[string]*pgxpool.Pool{},
		types:   map[string]map[uint32]string{},
	}
	p, err := d.pool(ctx, d.name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := p.QueryRow(ctx, "select current_database()").Scan(&d.name); err != nil {
		return nil, err
	}
	d.pools[d.name] = p
	return d, nil
}

func (d *postgres) pool(ctx context.Context, name string) (*pgxpool.Pool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if p := d.pools[name]; p != nil {
		return p, nil
	}
	cfg := d.base.Copy()
	cfg.ConnConfig.Database = name
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	d.pools[name] = p
	return p, nil
}

func (d *postgres) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	seen := map[*pgxpool.Pool]bool{}
	for _, p := range d.pools {
		if !seen[p] {
			seen[p] = true
			p.Close()
		}
	}
}

// tx runs fn in a transaction with a statement timeout. Read transactions are
// always rolled back.
func (d *postgres) tx(ctx context.Context, name string, write bool, fn func(pgx.Tx) error) error {
	p, err := d.pool(ctx, name)
	if err != nil {
		return err
	}
	mode := pgx.ReadOnly
	if write {
		mode = pgx.ReadWrite
	}
	tx, err := p.BeginTx(ctx, pgx.TxOptions{AccessMode: mode})
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, fmt.Sprintf("set local statement_timeout = %d", d.timeout.Milliseconds())); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	if write {
		return tx.Commit(ctx)
	}
	return nil
}

// jsonQuery returns the single JSON value produced by sql, so catalog queries
// need no row-mapping code.
func (d *postgres) jsonQuery(ctx context.Context, name, sql string, args ...any) (json.RawMessage, error) {
	var out []byte
	err := d.tx(ctx, name, false, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(&out)
	})
	return out, err
}

// collect reads at most max rows, using Postgres' own text output for values.
func collect(rows pgx.Rows, max, limit int) (*Result, []uint32, error) {
	defer rows.Close()
	res := &Result{Rows: [][]any{}}
	for rows.Next() {
		if len(res.Rows) == max {
			res.Truncated = true
			break
		}
		raw := rows.RawValues()
		row := make([]any, len(raw))
		for i, v := range raw {
			row[i] = clip(v, limit)
		}
		res.Rows = append(res.Rows, row)
	}
	var oids []uint32
	for _, f := range rows.FieldDescriptions() {
		res.Columns = append(res.Columns, Column{Name: f.Name})
		oids = append(oids, f.DataTypeOID)
	}
	rows.Close()
	res.Command = rows.CommandTag().String()
	return res, oids, rows.Err()
}

var textResults = pgx.QueryResultFormats{pgx.TextFormatCode}

// nameTypes fills in column type names, cached per database.
func (d *postgres) nameTypes(ctx context.Context, tx pgx.Tx, name string, res *Result, oids []uint32) error {
	d.mu.Lock()
	known := d.types[name]
	d.mu.Unlock()
	missing := known == nil
	for _, o := range oids {
		if _, ok := known[o]; !ok {
			missing = true
		}
	}
	if missing {
		rows, err := tx.Query(ctx, "select oid, format_type(oid, null) from pg_type")
		if err != nil {
			return err
		}
		known = map[uint32]string{}
		var oid uint32
		var typ string
		if _, err := pgx.ForEachRow(rows, []any{&oid, &typ}, func() error {
			known[oid] = typ
			return nil
		}); err != nil {
			return err
		}
		d.mu.Lock()
		d.types[name] = known
		d.mu.Unlock()
	}
	for i, o := range oids {
		res.Columns[i].Type = known[o]
	}
	return nil
}

func ident(name string) string { return pgx.Identifier{name}.Sanitize() }

func (t Target) pg() string { return pgx.Identifier{t.Schema, t.Table}.Sanitize() }

func (d *postgres) Traits() Traits {
	rows := []string{"Browse", "Structure", "SQL", "Export"}
	return Traits{
		ID: "postgres", Lang: "SQL",
		Groups: []Group{
			{"tables", "Tables", "table"}, {"views", "Views", "view"},
			{"matviews", "Materialized views", "matview"}, {"foreign", "Foreign tables", "foreign"},
			{"sequences", "Sequences", "sequence"}, {"functions", "Functions", "function"}, {"types", "Types", "type"},
		},
		Tabs: map[string][]string{
			"": {"Overview", "Diagram", "SQL"}, "table": append(rows, "Info"), "foreign": append(rows, "Info"),
			"view": append(rows, "Definition"), "matview": append(rows, "Definition", "Info"),
			"sequence": {"Browse", "SQL"}, "function": {"Definition", "SQL"}, "type": {"Definition", "SQL"},
		},
		Editable: []string{"table"},
		Ops:      []string{"=", "!=", "<", ">", "<=", ">=", "like", "ilike", "is null", "is not null"},
		Search:   true, Sort: true, Booleans: true,
		Explain:  []string{"Explain", "Analyze"},
		Template: "select * from {schema}.{table} limit 100;", Quote: `"`, Starter: "select now();",
		DefaultSchema: "public", serverTimeout: true,
	}
}

func (d *postgres) Info(ctx context.Context) (*Info, error) {
	raw, err := d.jsonQuery(ctx, d.name, sqlInfo)
	if err != nil {
		return nil, err
	}
	info := &Info{Product: "PostgreSQL", Host: d.base.ConnConfig.Host, Current: d.name, Counted: "tables"}
	return info, json.Unmarshal(raw, info)
}

func (d *postgres) Tree(ctx context.Context, db string) (any, error) {
	return d.jsonQuery(ctx, db, sqlTree)
}

func (d *postgres) Structure(ctx context.Context, t Target) (any, error) {
	return d.jsonQuery(ctx, t.DB, sqlStructure, t.pg())
}

func (d *postgres) Diagram(ctx context.Context, db, schema string) (any, error) {
	return d.jsonQuery(ctx, db, sqlDiagram, schema)
}

func (d *postgres) Definition(ctx context.Context, t Target, oid string) (any, error) {
	switch t.Kind {
	case "function":
		return d.jsonQuery(ctx, t.DB, sqlFunctionDef, oid)
	case "type":
		return d.jsonQuery(ctx, t.DB, sqlTypeDef, oid)
	default:
		return d.jsonQuery(ctx, t.DB, sqlViewDef, t.pg())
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

var operators = map[string]string{
	"=": "=", "!=": "<>", "<": "<", ">": ">", "<=": "<=", ">=": ">=",
	"like": "like", "ilike": "ilike", "is null": "is null", "is not null": "is not null",
}

// clauses builds WHERE and ORDER BY from the request. Column names are checked
// against the catalog and values are always bound parameters.
func clauses(q RowQuery, m meta) (where, order string, args []any, err error) {
	var conds []string
	for _, f := range q.Filters {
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
	if s := q.Search; s != "" {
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
	if s := q.Sort; s != "" && slices.Contains(m.columns, s) {
		dir := " asc"
		if q.Desc {
			dir = " desc"
		}
		by = append(by, ident(s)+dir)
	}
	for _, c := range m.pk {
		if c != q.Sort {
			by = append(by, ident(c))
		}
	}
	if len(by) > 0 {
		order = " order by " + strings.Join(by, ", ")
	}
	return
}

func (d *postgres) Rows(ctx context.Context, t Target, q RowQuery) (*Page, error) {
	rel := t.pg()
	page := &Page{Offset: q.Offset, Limit: q.Limit}
	err := d.tx(ctx, t.DB, false, func(tx pgx.Tx) error {
		m, err := loadMeta(ctx, tx, rel)
		if err != nil {
			return err
		}
		where, order, args, err := clauses(q, m)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx,
			fmt.Sprintf("select * from %s%s%s limit %d offset %d", rel, where, order, q.Limit, q.Offset),
			append([]any{textResults}, args...)...)
		if err != nil {
			return err
		}
		res, oids, err := collect(rows, q.Limit, cellLimit)
		if err != nil {
			return err
		}
		if err := d.nameTypes(ctx, tx, t.DB, res, oids); err != nil {
			return err
		}
		page.Columns, page.Rows, page.PK = res.Columns, res.Rows, m.pk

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
			page.Capped = !exact
		}
		page.count(total, exact)
		return nil
	})
	return page, err
}

// keyWhere matches exactly one row by primary key.
func keyWhere(m meta, key map[string]*string, args []any) (string, []any, error) {
	if len(m.pk) == 0 {
		return "", nil, errNoKey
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

func (d *postgres) Row(ctx context.Context, t Target, key map[string]*string) (*Result, error) {
	rel := t.pg()
	var res *Result
	err := d.tx(ctx, t.DB, false, func(tx pgx.Tx) error {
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

func (d *postgres) Change(ctx context.Context, t Target, changes []rowChange) error {
	rel := t.pg()
	return d.tx(ctx, t.DB, true, func(tx pgx.Tx) error {
		m, err := loadMeta(ctx, tx, rel)
		if err != nil {
			return err
		}
		for _, c := range changes {
			if err := apply(ctx, tx, rel, m, c); err != nil {
				return fmt.Errorf("could not %s row, nothing was saved: %w", c.Action, err)
			}
		}
		return nil
	})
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

// Query runs SQL from the editor. Read-only mode sends one statement inside a
// read-only transaction. Write mode runs the script as psql would.
func (d *postgres) Query(ctx context.Context, db, text string, mode queryMode) (*Result, error) {
	switch mode.Explain {
	case "Explain":
		text = "explain " + text
	case "Analyze":
		text = "explain (analyze, buffers) " + text
	}
	p, err := d.pool(ctx, db)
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

	setup := fmt.Sprintf("set statement_timeout = %d", d.timeout.Milliseconds())
	if _, err := raw.Exec(ctx, setup); err != nil {
		return nil, err
	}
	var res *Result
	var oids []uint32

	if mode.Write {
		mrr := raw.PgConn().Exec(ctx, text)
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
		rows, err := tx.Query(ctx, text, textResults)
		if err != nil {
			return nil, err
		}
		if res, oids, err = collect(rows, sqlCap, cellLimit*10); err != nil {
			return nil, err
		}
	}
	if len(oids) > 0 {
		if err := d.tx(ctx, db, false, func(tx pgx.Tx) error {
			return d.nameTypes(ctx, tx, db, res, oids)
		}); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func (d *postgres) Export(ctx context.Context, t Target, q RowQuery, out *download) error {
	rel := t.pg()
	return d.tx(ctx, t.DB, false, func(tx pgx.Tx) error {
		// Exports may legitimately run long.
		if _, err := tx.Exec(ctx, "set local statement_timeout = 0"); err != nil {
			return err
		}
		m, err := loadMeta(ctx, tx, rel)
		if err != nil {
			return err
		}
		where, order, args, err := clauses(q, m)
		if err != nil {
			return err
		}
		sql := "select * from " + rel + where + order
		if out.asJSON {
			sql = "select row_to_json(x) from (" + sql + ") x"
		}
		rows, err := tx.Query(ctx, sql, append([]any{textResults}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		out.begin(m.columns)
		rec := make([]any, len(m.columns))
		for rows.Next() {
			if out.asJSON {
				err = out.raw(rows.RawValues()[0])
			} else {
				for i, v := range rows.RawValues() {
					rec[i] = clip(v, 0)
				}
				err = out.row(rec)
			}
			if err != nil {
				return err
			}
		}
		return rows.Err()
	})
}

// pgMessage unwraps a server error into its message, detail and hint.
func pgMessage(err error) string {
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
	return msg
}
