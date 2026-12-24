package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	neturl "net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"
)

// sqliteDB opens the file twice: a handle that cannot write, for browsing, and
// one that can, for saving.
type sqliteDB struct {
	sqlCore
	path   string
	ro, rw *sql.DB
	dsn    map[bool]string // by "may write"
}

func openSQLite(ctx context.Context, path string, write bool) (*sqliteDB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	// SQLite would silently create a missing file.
	if st, err := os.Stat(abs); err != nil {
		return nil, err
	} else if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a file", abs)
	}
	slash := filepath.ToSlash(abs)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash // Windows drive letter
	}
	base := (&neturl.URL{Scheme: "file", Path: slash}).String()
	s := &sqliteDB{path: abs, dsn: map[bool]string{
		false: base + "?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)",
		true:  base + "?mode=rw&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)",
	}}
	s.d = s
	if s.ro, err = sql.Open("sqlite", s.dsn[false]); err != nil {
		return nil, err
	}
	s.ro.SetMaxOpenConns(4)
	if write {
		s.rw, err = sql.Open("sqlite", s.dsn[true]+"&_txlock=immediate")
		if err != nil {
			return nil, err
		}
		s.rw.SetMaxOpenConns(2)
	}
	var n int
	return s, s.ro.QueryRowContext(ctx, "select count(*) from sqlite_master").Scan(&n)
}

func (s *sqliteDB) Close() {
	s.ro.Close()
	if s.rw != nil {
		s.rw.Close()
	}
}

func (s *sqliteDB) Traits() Traits {
	return Traits{
		ID: "sqlite", Lang: "SQL",
		Groups: []Group{{"tables", "Tables", "table"}, {"views", "Views", "view"}, {"triggers", "Triggers", "trigger"}},
		Tabs: map[string][]string{
			"":        {"Overview", "Diagram", "SQL"},
			"table":   {"Browse", "Structure", "SQL", "Export", "Definition", "Info"},
			"view":    {"Browse", "Structure", "SQL", "Export", "Definition"},
			"trigger": {"Definition", "SQL"},
		},
		Editable: []string{"table"}, Ops: sqlOpList, Search: true, Sort: true,
		Explain:  []string{"Explain"},
		Template: "select * from {table} limit 100;", Quote: `"`, Starter: "select sqlite_version();",
		DefaultSchema: "main",
	}
}

func (s *sqliteDB) Info(ctx context.Context) (*Info, error) {
	name := filepath.Base(s.path)
	info := &Info{Product: "SQLite", Host: filepath.Dir(s.path), Current: name, Databases: []string{name}, Counted: "tables"}
	err := s.ro.QueryRowContext(ctx, "select sqlite_version(), (select count(*) from sqlite_master where type = 'table' and name not like 'sqlite|_%' escape '|')").
		Scan(&info.Version, &info.Tables)
	return info, err
}

const sqliteObjects = `select name, type from pragma_table_list
 where schema = 'main' and type <> 'shadow' and name not like 'sqlite|_%' escape '|' order by name`

func (s *sqliteDB) Tree(ctx context.Context, _ string) (any, error) {
	schema := Schema{Name: "main"}
	objects, err := list(ctx, s.ro, sqliteObjects)
	if err != nil {
		return nil, err
	}
	for _, o := range objects {
		if o[1] == "view" {
			schema.Views = append(schema.Views, Object{Name: o[0]})
		} else {
			schema.Tables = append(schema.Tables, Object{Name: o[0]})
		}
	}
	triggers, err := list(ctx, s.ro, "select name from sqlite_master where type = 'trigger' order by name")
	for _, t := range triggers {
		schema.Triggers = append(schema.Triggers, Object{Name: t[0]})
	}
	return []Schema{schema}, err
}

func (s *sqliteDB) Structure(ctx context.Context, t Target) (any, error) {
	out, err := s.structure(ctx, t.Table)
	if err != nil {
		return nil, err
	}
	indexes, err := list(ctx, s.ro, `select l.name, l."unique", l.origin, l.partial,
	  (select group_concat(coalesce(name, '<expression>'), ', ') from pragma_index_info(l.name)),
	  (select sql from sqlite_master where type = 'index' and name = l.name)
	  from pragma_index_list(?) l order by l.name`, t.Table)
	if err != nil {
		return nil, err
	}
	for _, i := range indexes {
		def := i[5]
		if def == "" {
			def = map[string]string{"pk": "PRIMARY KEY", "u": "UNIQUE"}[i[2]] + " (" + i[4] + ")"
		}
		out.Indexes = append(out.Indexes, Index{Name: i[0], Def: def})
	}
	refs, err := list(ctx, s.ro, `select m.name, group_concat(f."from", ', '), group_concat(coalesce(f."to", ''), ', ')
	  from sqlite_master m, pragma_foreign_key_list(m.name) f
	 where m.type = 'table' and lower(f."table") = lower(?) group by m.name, f.id`, t.Table)
	if err != nil {
		return nil, err
	}
	for _, r := range refs {
		out.ReferencedBy = append(out.ReferencedBy, Reference{From: r[0],
			Def: fmt.Sprintf("FOREIGN KEY (%s) REFERENCES %s (%s)", r[1], t.Table, r[2])})
	}
	var page, pages, free int64
	var journal, encoding string
	err = s.ro.QueryRowContext(ctx, `select (select page_size from pragma_page_size), (select page_count from pragma_page_count),
	  (select freelist_count from pragma_freelist_count), (select journal_mode from pragma_journal_mode), (select encoding from pragma_encoding)`).
		Scan(&page, &pages, &free, &journal, &encoding)
	out.Stats = [][2]any{{"file", s.path}, {"databaseBytes", page * pages}, {"freeBytes", page * free},
		{"pageBytes", page}, {"journalMode", journal}, {"encoding", encoding}}
	return out, err
}

// structure loads columns and foreign keys.
func (s *sqliteDB) structure(ctx context.Context, table string) (*Structure, error) {
	out := newStructure()
	fields, pk, _, err := s.fields(ctx, s.ro, Target{Table: table})
	if err != nil {
		return nil, err
	}
	out.Columns, out.PK = fields, append(out.PK, pk...)
	keys, err := list(ctx, s.ro, `select id, "table", "from", "to" from pragma_foreign_key_list(?) order by id, seq`, table)
	if err != nil {
		return nil, err
	}
	last := ""
	for _, k := range keys {
		if k[0] != last || len(out.FKs) == 0 {
			last = k[0]
			out.FKs = append(out.FKs, ForeignKey{Schema: "main", Table: k[1]})
		}
		f := &out.FKs[len(out.FKs)-1]
		f.Columns = append(f.Columns, k[2])
		if k[3] != "" {
			f.RefColumns = append(f.RefColumns, k[3])
		}
	}
	for i := range out.FKs {
		f := &out.FKs[i]
		if len(f.RefColumns) == 0 { // "references parent" means its primary key
			if _, f.RefColumns, _, err = s.fields(ctx, s.ro, Target{Table: f.Table}); err != nil {
				f.RefColumns, err = f.Columns, nil // the parent does not exist
			}
		}
		out.Constraints = append(out.Constraints, Constraint{Name: "foreign key", Def: f.def()})
	}
	return out, nil
}

func (s *sqliteDB) Diagram(ctx context.Context, _, _ string) (any, error) {
	objects, err := list(ctx, s.ro, sqliteObjects)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, o := range objects {
		if o[1] == "table" {
			names = append(names, o[0])
		}
	}
	return buildDiagram(names, func(name string) (*Structure, error) { return s.structure(ctx, name) })
}

func (s *sqliteDB) Definition(ctx context.Context, t Target, _ string) (any, error) {
	var def string
	err := s.ro.QueryRowContext(ctx, "select sql from sqlite_master where name = ? and type in ('table', 'view', 'trigger')", t.Table).Scan(&def)
	return def + ";", err
}

// ---------- dialect ----------

func (s *sqliteDB) quote(name string) string { return quoteWith(`"`, name) }
func (s *sqliteDB) relation(t Target) string { return "main." + s.quote(t.Table) }

func (s *sqliteDB) fields(ctx context.Context, q querier, t Target) ([]Field, []string, int64, error) {
	rows, err := list(ctx, q, `select name, type, "notnull", dflt_value, pk, hidden, dflt_value is null from pragma_table_xinfo(?) where hidden <> 1 order by cid`, t.Table)
	if err != nil {
		return nil, nil, 0, err
	}
	if len(rows) == 0 {
		return nil, nil, 0, fmt.Errorf("no such table: %s", t.Table)
	}
	var fields []Field
	keys := map[int64]string{}
	for _, r := range rows {
		f := Field{Name: r[0], Type: r[1], NotNull: r[2] != "0", Generated: r[5] != "0"}
		if r[6] == "0" {
			f.Default = &r[3]
		}
		if n := atoi(r[4]); n > 0 {
			keys[n] = f.Name
		}
		fields = append(fields, f)
	}
	var pk []string
	for i := int64(1); i <= int64(len(keys)); i++ {
		pk = append(pk, keys[i])
	}
	if len(pk) == 1 {
		i := slices.IndexFunc(fields, func(f Field) bool { return f.Name == pk[0] })
		fields[i].Identity = strings.EqualFold(fields[i].Type, "integer") // the rowid
	}
	return fields, pk, 0, nil
}

// Wrapping every column keeps the stored text: the driver would reformat dates.
func (s *sqliteDB) cell(_ Field, col string) string {
	return "case typeof(" + col + ") when 'blob' then '0x' || hex(" + col + ") else cast(" + col + " as text) end"
}

func (s *sqliteDB) asText(f Field, col string) string { return s.cell(f, col) }

// typeless columns keep each value's own type; any other declared type makes
// SQLite convert text that is stored in, or compared with, the column.
func typeless(typ string) bool {
	typ = strings.ToUpper(typ)
	return typ == "" || typ == "ANY" || strings.Contains(typ, "BLOB")
}

func (s *sqliteDB) equals(f Field, col, text string) (string, any) {
	if b, ok := hexValue(f, text); ok {
		return col + " = ?", b
	}
	if typeless(f.Type) {
		return s.cell(f, col) + " = ?", text // compare as shown
	}
	return col + " = ?", text
}

func (s *sqliteDB) store(f Field, text string) any {
	if b, ok := hexValue(f, text); ok {
		return b
	}
	if !typeless(f.Type) {
		return text
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil && strconv.FormatInt(n, 10) == text {
		return n
	}
	if jsonNumber.MatchString(text) {
		if n, err := strconv.ParseFloat(text, 64); err == nil {
			return n
		}
	}
	return text
}

// hexValue reads 0x... as bytes, except in columns meant for text.
func hexValue(f Field, text string) ([]byte, bool) {
	typ := strings.ToUpper(f.Type)
	if !strings.HasPrefix(text, "0x") || strings.Contains(typ, "CHAR") || strings.Contains(typ, "TEXT") || strings.Contains(typ, "CLOB") {
		return nil, false
	}
	b := parseBinary(text)
	return b, string(b) != text
}

func (s *sqliteDB) emptyInsert(rel string) string { return "insert into " + rel + " default values" }

func (s *sqliteDB) tx(ctx context.Context, _ string, write bool, fn func(querier) error) error {
	db := s.ro
	if write {
		if db = s.rw; db == nil {
			return errors.New("the file was opened read-only")
		}
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: !write})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil || !write {
		return err
	}
	return tx.Commit()
}

func (s *sqliteDB) editor(ctx context.Context, _ string, write bool) (*sql.Conn, func(), error) {
	db, err := sql.Open("sqlite", s.dsn[write && s.rw != nil])
	if err != nil {
		return nil, nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	return conn, func() { conn.Close(); db.Close() }, nil
}

func (s *sqliteDB) explain(text, _ string) string { return "explain query plan " + text }

func (s *sqliteDB) affected(ctx context.Context, conn *sql.Conn) string {
	var n int64
	conn.QueryRowContext(ctx, "select total_changes()").Scan(&n)
	return fmt.Sprintf("OK · %d rows affected", n)
}

// Query draws the plan as a tree; everything else is shared.
func (s *sqliteDB) Query(ctx context.Context, db, text string, mode queryMode) (*Result, error) {
	res, err := s.sqlCore.Query(ctx, db, text, mode)
	if err != nil || mode.Explain == "" || len(res.Columns) != 4 {
		return res, err
	}
	depth := map[any]int{"0": 0}
	out := &Result{Columns: []Column{{"plan", "text"}}, Rows: [][]any{}, Command: "Plan"}
	for _, r := range res.Rows {
		d := depth[r[1]]
		depth[r[0]] = d + 1
		detail, _ := r[3].(string)
		out.Rows = append(out.Rows, []any{strings.Repeat("  ", d) + detail})
	}
	return out, nil
}
