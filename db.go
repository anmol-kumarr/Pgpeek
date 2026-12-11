package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// cellLimit is the number of characters of one value sent to the grid.
const cellLimit = 300

// DB holds one small connection pool per database on the server.
type DB struct {
	base    *pgxpool.Config
	name    string // database named in the URL
	timeout time.Duration

	mu    sync.Mutex
	pools map[string]*pgxpool.Pool
	types map[string]map[uint32]string
}

func openDB(ctx context.Context, url string, timeout time.Duration) (*DB, error) {
	// Neon hands out sslmode=require, which alone would not check the server's
	// certificate. Neon's certificates are publicly trusted, so verify them.
	url = strings.Replace(url, "sslmode=require", "sslmode=verify-full", 1)
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 4
	cfg.MinConns = 0
	cfg.MaxConnIdleTime = time.Minute // lets Neon scale to zero
	// No named prepared statements, so pooled (PgBouncer) endpoints work.
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec

	d := &DB{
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

func (d *DB) pool(ctx context.Context, name string) (*pgxpool.Pool, error) {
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

func (d *DB) Close() {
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

// describe collects what the terminal status panel shows.
func (d *DB) describe(ctx context.Context, s *session) error {
	s.database, s.host = d.name, d.base.ConnConfig.Host
	return d.tx(ctx, d.name, false, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select current_user, current_setting('server_version'),
  (select count(*) from pg_class c join pg_namespace n on n.oid = c.relnamespace
    where c.relkind in ('r', 'p') and not c.relispartition
      and n.nspname not in ('pg_catalog', 'information_schema'))`).Scan(&s.user, &s.version, &s.tables)
	})
}

// tx runs fn in a transaction with a statement timeout. Read transactions are
// always rolled back.
func (d *DB) tx(ctx context.Context, name string, write bool, fn func(pgx.Tx) error) error {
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
func (d *DB) jsonQuery(ctx context.Context, name, sql string, args ...any) (json.RawMessage, error) {
	var out []byte
	err := d.tx(ctx, name, false, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(&out)
	})
	return out, err
}

type Column struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type Result struct {
	Columns   []Column `json:"columns"`
	Rows      [][]any  `json:"rows"`
	Command   string   `json:"command,omitempty"`
	Truncated bool     `json:"truncated,omitempty"` // row cap reached
}

// clip shortens long values; a clipped cell is sent as {"v": prefix, "n": size}.
func clip(b []byte, limit int) any {
	if b == nil {
		return nil
	}
	if limit <= 0 || len(b) <= limit {
		return string(b)
	}
	end := limit
	for end > 0 && b[end]&0xC0 == 0x80 { // do not split a UTF-8 rune
		end--
	}
	return map[string]any{"v": string(b[:end]), "n": len(b)}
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
func (d *DB) nameTypes(ctx context.Context, tx pgx.Tx, name string, res *Result, oids []uint32) error {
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
