package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	neturl "net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
)

// mysqlDB serves MySQL and MariaDB, with one small pool per database.
type mysqlDB struct {
	sqlCore
	cfg     *mysql.Config
	name    string
	version string
	maria   bool
	timeout time.Duration

	mu    sync.Mutex
	pools map[string]*sql.DB
}

var mysqlSystem = []string{"information_schema", "mysql", "performance_schema", "sys"}

func openMySQL(ctx context.Context, url string, timeout time.Duration) (*mysqlDB, error) {
	cfg, err := mysqlConfig(url)
	if err != nil {
		return nil, err
	}
	m := &mysqlDB{cfg: cfg, name: cfg.DBName, timeout: timeout, pools: map[string]*sql.DB{}}
	m.d = m

	// Ask for the version first: the timeout setting depends on it.
	probe, err := m.open(cfg)
	if err != nil {
		return nil, err
	}
	defer probe.Close()
	if err := probe.QueryRowContext(ctx, "select version()").Scan(&m.version); err != nil {
		return nil, err
	}
	m.maria = strings.Contains(strings.ToLower(m.version), "mariadb")
	switch {
	case m.maria:
		cfg.Params = map[string]string{"max_statement_time": fmt.Sprintf("%.3f", timeout.Seconds())}
	case !strings.HasPrefix(m.version, "5."):
		cfg.Params = map[string]string{
			"max_execution_time":              fmt.Sprint(timeout.Milliseconds()),
			"information_schema_stats_expiry": "0", // otherwise sizes can be a day old
		}
	}
	if m.name == "" {
		dbs, err := m.databases(ctx, probe)
		if err != nil {
			return nil, err
		}
		if m.name = "information_schema"; len(dbs) > 0 {
			m.name = dbs[0]
		}
	}
	_, err = m.pool(m.name)
	return m, err
}

// mysqlConfig reads a URL such as mysql://user:password@host:3306/db?ssl-mode=REQUIRED.
func mysqlConfig(url string) (*mysql.Config, error) {
	u, err := neturl.Parse(url)
	if err != nil {
		return nil, errors.New("the URL could not be read; special characters in the password must be percent-encoded")
	}
	cfg := mysql.NewConfig()
	cfg.User = u.User.Username()
	cfg.Passwd, _ = u.User.Password()
	cfg.DBName = strings.Trim(u.Path, "/")
	cfg.Net, cfg.Addr = "tcp", u.Host
	if u.Port() == "" {
		cfg.Addr = u.Hostname() + ":3306"
		if strings.Contains(u.Hostname(), ":") {
			cfg.Addr = "[" + u.Hostname() + "]:3306"
		}
	}
	q := u.Query()
	if s := q.Get("socket"); s != "" {
		cfg.Net, cfg.Addr = "unix", s
	}
	mode, ca := "", q.Get("tls-ca")+q.Get("ssl-ca")
	for _, name := range []string{"ssl-mode", "sslmode", "ssl", "tls", "sslaccept"} {
		if v := q.Get(name); v != "" {
			mode = strings.ToLower(strings.ReplaceAll(v, "_", "-"))
		}
	}
	if ca != "" && mode != "skip-verify" {
		if cfg.TLS, err = trust(ca); err != nil {
			return nil, err
		}
		mode = "true"
	}
	switch mode {
	case "", "prefer", "preferred":
		cfg.TLSConfig = "preferred"
	case "false", "0", "disable", "disabled":
		cfg.TLSConfig = "false"
	case "skip-verify":
		cfg.TLSConfig = "skip-verify"
	default:
		cfg.TLSConfig = "true" // required, verify-ca, strict, ...: always check the certificate
	}
	cfg.Timeout = 20 * time.Second
	cfg.ClientFoundRows = true   // an update that changes nothing still matched its row
	cfg.InterpolateParams = true // text protocol: values arrive as the server prints them
	cfg.Logger = &mysql.NopLogger{}
	return cfg, nil
}

func (m *mysqlDB) open(cfg *mysql.Config) (*sql.DB, error) {
	c, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(4)
	db.SetConnMaxIdleTime(time.Minute)
	return db, nil
}

func (m *mysqlDB) pool(name string) (*sql.DB, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if db := m.pools[name]; db != nil {
		return db, nil
	}
	cfg := m.cfg.Clone()
	cfg.DBName = name
	db, err := m.open(cfg)
	if err == nil {
		m.pools[name] = db
	}
	return db, err
}

func (m *mysqlDB) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, db := range m.pools {
		db.Close()
	}
}

func (m *mysqlDB) Traits() Traits {
	return Traits{
		ID: "mysql", Lang: "SQL",
		Groups: []Group{
			{"tables", "Tables", "table"}, {"views", "Views", "view"},
			{"functions", "Routines", "function"}, {"triggers", "Triggers", "trigger"},
		},
		Tabs: map[string][]string{
			"":         {"Overview", "Diagram", "SQL"},
			"table":    {"Browse", "Structure", "SQL", "Export", "Definition", "Info"},
			"view":     {"Browse", "Structure", "SQL", "Export", "Definition"},
			"function": {"Definition", "SQL"}, "trigger": {"Definition", "SQL"},
		},
		Editable: []string{"table"}, Ops: sqlOpList, Search: true, Sort: true,
		Explain:  []string{"Explain", "Analyze"},
		Template: "select * from {schema}.{table} limit 100;", Quote: "`", Starter: "select now();",
		DefaultSchema: m.name,
	}
}

func (m *mysqlDB) databases(ctx context.Context, q querier) ([]string, error) {
	rows, err := list(ctx, q, "show databases")
	var out []string
	for _, r := range rows {
		if !slices.Contains(mysqlSystem, strings.ToLower(r[0])) || r[0] == m.name {
			out = append(out, r[0])
		}
	}
	return out, err
}

func (m *mysqlDB) Info(ctx context.Context) (*Info, error) {
	db, err := m.pool(m.name)
	if err != nil {
		return nil, err
	}
	info := &Info{Product: "MySQL", Version: m.version, Host: m.cfg.Addr, Current: m.name, Counted: "tables"}
	if m.maria {
		info.Product = "MariaDB"
	}
	if info.Databases, err = m.databases(ctx, db); err != nil {
		return nil, err
	}
	if !slices.Contains(info.Databases, m.name) {
		info.Databases = append(info.Databases, m.name)
	}
	err = db.QueryRowContext(ctx, "select current_user(), (select count(*) from information_schema.tables where table_schema = ? and table_type = 'BASE TABLE')",
		m.name).Scan(&info.User, &info.Tables)
	return info, err
}

// Tree shows one schema: MySQL uses "database" and "schema" for the same thing.
func (m *mysqlDB) Tree(ctx context.Context, name string) (any, error) {
	db, err := m.pool(name)
	if err != nil {
		return nil, err
	}
	schema := Schema{Name: name}
	tables, err := list(ctx, db, `select table_name, table_type, table_rows, data_length + index_length
	  from information_schema.tables where table_schema = ? order by table_name`, name)
	if err != nil {
		return nil, err
	}
	for _, t := range tables {
		if strings.Contains(t[1], "VIEW") {
			schema.Views = append(schema.Views, Object{Name: t[0]})
		} else {
			schema.Tables = append(schema.Tables, Object{Name: t[0], Rows: ptr(atoi(t[2])), Size: ptr(atoi(t[3]))})
		}
	}
	routines, err := list(ctx, db, `select routine_name, lower(routine_type) from information_schema.routines
	  where routine_schema = ? order by routine_name`, name)
	if err != nil {
		return nil, err
	}
	for _, r := range routines {
		schema.Functions = append(schema.Functions, Object{Name: r[0], OID: r[1] + ":" + r[0]})
	}
	triggers, err := list(ctx, db, `select trigger_name from information_schema.triggers where trigger_schema = ? order by trigger_name`, name)
	for _, t := range triggers {
		schema.Triggers = append(schema.Triggers, Object{Name: t[0]})
	}
	return []Schema{schema}, err
}

const mysqlForeignKeys = `select k.constraint_name, k.table_name, k.column_name,
  k.referenced_table_schema, k.referenced_table_name, k.referenced_column_name
  from information_schema.key_column_usage k
 where %s and k.referenced_table_name is not null order by k.table_name, k.constraint_name, k.ordinal_position`

func foreignKeys(rows [][]string) (names []string, keys []ForeignKey) {
	last := ""
	for _, r := range rows {
		if id := r[1] + "\x00" + r[0]; id != last {
			last = id
			names = append(names, r[1])
			keys = append(keys, ForeignKey{Name: r[0], DB: r[3], Schema: r[3], Table: r[4]})
		}
		k := &keys[len(keys)-1]
		k.Columns, k.RefColumns = append(k.Columns, r[2]), append(k.RefColumns, r[5])
	}
	return
}

func (m *mysqlDB) Structure(ctx context.Context, t Target) (any, error) {
	db, err := m.pool(t.DB)
	if err != nil {
		return nil, err
	}
	out := newStructure()
	fields, pk, _, err := m.fields(ctx, db, t)
	if err != nil {
		return nil, err
	}
	out.Columns, out.PK = fields, append(out.PK, pk...)

	indexes, err := list(ctx, db, `select index_name, min(non_unique), min(index_type),
	  group_concat(coalesce(column_name, '<expression>') order by seq_in_index separator ', ')
	  from information_schema.statistics where table_schema = ? and table_name = ? group by index_name order by index_name`, t.Schema, t.Table)
	if err != nil {
		return nil, err
	}
	for _, i := range indexes {
		kind := i[2]
		if i[1] == "0" {
			kind = "UNIQUE " + kind
		}
		out.Indexes = append(out.Indexes, Index{Name: i[0], Def: kind + " (" + i[3] + ")"})
	}
	rows, err := list(ctx, db, fmt.Sprintf(mysqlForeignKeys, "k.table_schema = ? and k.table_name = ?"), t.Schema, t.Table)
	if err != nil {
		return nil, err
	}
	_, keys := foreignKeys(rows)
	for _, k := range keys {
		out.FKs = append(out.FKs, k)
		out.Constraints = append(out.Constraints, Constraint{k.Name, k.def()})
	}
	// Servers before MySQL 8.0.16 have no such view.
	checks, _ := list(ctx, db, `select c.constraint_name, c.check_clause from information_schema.check_constraints c
	  join information_schema.table_constraints t on t.constraint_schema = c.constraint_schema and t.constraint_name = c.constraint_name
	 where t.table_schema = ? and t.table_name = ? and t.constraint_type = 'CHECK'`, t.Schema, t.Table)
	for _, c := range checks {
		out.Constraints = append(out.Constraints, Constraint{c[0], "CHECK (" + c[1] + ")"})
	}
	rows, err = list(ctx, db, fmt.Sprintf(mysqlForeignKeys, "k.referenced_table_schema = ? and k.referenced_table_name = ?"), t.Schema, t.Table)
	if err != nil {
		return nil, err
	}
	names, keys := foreignKeys(rows)
	for i, k := range keys {
		out.ReferencedBy = append(out.ReferencedBy, Reference{Name: k.Name, From: names[i], Def: k.def()})
	}
	stats, err := list(ctx, db, `select engine, row_format, table_collation, table_rows, data_length, index_length, data_free, auto_increment, create_time, update_time, table_comment
	  from information_schema.tables where table_schema = ? and table_name = ?`, t.Schema, t.Table)
	if err != nil || len(stats) == 0 {
		return out, err
	}
	for i, name := range []string{"engine", "rowFormat", "collation", "estimatedRows", "tableBytes", "indexBytes", "freeBytes", "nextAutoIncrement", "created", "updated", "comment"} {
		var v any
		if s := stats[0][i]; s != "" {
			v = s
			if strings.HasSuffix(name, "Bytes") {
				v = atoi(s)
			}
		}
		out.Stats = append(out.Stats, [2]any{name, v})
	}
	return out, nil
}

func (m *mysqlDB) Diagram(ctx context.Context, name, _ string) (any, error) {
	db, err := m.pool(name)
	if err != nil {
		return nil, err
	}
	// Two queries for the whole schema, however many tables it has.
	tables := []string{}
	all := map[string]*Structure{}
	columns, err := list(ctx, db, `select c.table_name, c.column_name, c.column_type, c.column_key
	  from information_schema.columns c join information_schema.tables t on t.table_schema = c.table_schema and t.table_name = c.table_name
	 where c.table_schema = ? and t.table_type = 'BASE TABLE' order by c.table_name, c.ordinal_position`, name)
	if err != nil {
		return nil, err
	}
	for _, c := range columns {
		s := all[c[0]]
		if s == nil {
			s = newStructure()
			all[c[0]] = s
			tables = append(tables, c[0])
		}
		s.Columns = append(s.Columns, Field{Name: c[1], Type: c[2]})
		if c[3] == "PRI" {
			s.PK = append(s.PK, c[1])
		}
	}
	rows, err := list(ctx, db, fmt.Sprintf(mysqlForeignKeys, "k.table_schema = ?"), name)
	if err != nil {
		return nil, err
	}
	names, keys := foreignKeys(rows)
	for i, k := range keys {
		if s := all[names[i]]; s != nil && k.Schema == name {
			s.FKs = append(s.FKs, k)
		}
	}
	return buildDiagram(tables, func(name string) (*Structure, error) { return all[name], nil })
}

func (m *mysqlDB) Definition(ctx context.Context, t Target, oid string) (any, error) {
	db, err := m.pool(t.DB)
	if err != nil {
		return nil, err
	}
	what, name, column := "table", t.Table, "Create Table"
	switch t.Kind {
	case "view":
		what, column = "view", "Create View"
	case "trigger":
		what, column = "trigger", "SQL Original Statement"
	case "function":
		what, name, _ = strings.Cut(oid, ":")
		if what != "procedure" {
			what = "function"
		}
		column = "Create " + strings.ToUpper(what[:1]) + what[1:]
	}
	rows, err := db.QueryContext(ctx, "show create "+what+" "+m.quote(t.Schema)+"."+m.quote(name))
	if err != nil {
		return nil, err
	}
	res, err := collectSQL(rows, 1, 0, false)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(res.Columns, func(c Column) bool { return strings.EqualFold(c.Name, column) })
	if i < 0 || len(res.Rows) == 0 || res.Rows[0][i] == nil {
		return nil, errors.New("the server did not return a definition; this user may not be allowed to see it")
	}
	return res.Rows[0][i], nil
}

// ---------- dialect ----------

func (m *mysqlDB) quote(name string) string { return quoteWith("`", name) }
func (m *mysqlDB) relation(t Target) string { return m.quote(t.Schema) + "." + m.quote(t.Table) }

var enumValue = regexp.MustCompile(`'((?:[^']|'')*)'`)

func (m *mysqlDB) fields(ctx context.Context, q querier, t Target) ([]Field, []string, int64, error) {
	rows, err := list(ctx, q, `select column_name, column_type, is_nullable, column_default, extra, column_comment, column_default is null
	  from information_schema.columns where table_schema = ? and table_name = ? order by ordinal_position`, t.Schema, t.Table)
	if err != nil {
		return nil, nil, 0, err
	}
	if len(rows) == 0 {
		return nil, nil, 0, fmt.Errorf("no such table: %s.%s", t.Schema, t.Table)
	}
	var fields []Field
	for _, r := range rows {
		extra := strings.ToLower(r[4])
		f := Field{
			Name: r[0], Type: r[1], NotNull: r[2] == "NO", Comment: r[5],
			Identity:  strings.Contains(extra, "auto_increment"),
			Generated: strings.Contains(extra, "virtual generated") || strings.Contains(extra, "stored generated"),
		}
		if r[6] == "0" && !(m.maria && r[3] == "NULL") {
			f.Default = &r[3]
		}
		if strings.HasPrefix(f.Type, "enum(") {
			for _, v := range enumValue.FindAllStringSubmatch(f.Type, -1) {
				f.Enum = append(f.Enum, strings.ReplaceAll(v[1], "''", "'"))
			}
		}
		fields = append(fields, f)
	}
	keys, err := list(ctx, q, `select column_name from information_schema.key_column_usage
	  where table_schema = ? and table_name = ? and constraint_name = 'PRIMARY' order by ordinal_position`, t.Schema, t.Table)
	if err != nil {
		return nil, nil, 0, err
	}
	var pk []string
	for _, k := range keys {
		pk = append(pk, k[0])
	}
	est, err := list(ctx, q, "select table_rows from information_schema.tables where table_schema = ? and table_name = ?", t.Schema, t.Table)
	if err != nil || len(est) == 0 {
		return fields, pk, 0, err
	}
	return fields, pk, atoi(est[0][0]), nil
}

func (m *mysqlDB) cell(_ Field, col string) string   { return col }
func (m *mysqlDB) asText(_ Field, col string) string { return "convert(" + col + " using utf8mb4)" }

func (m *mysqlDB) equals(f Field, col, text string) (string, any) {
	if strings.HasPrefix(f.Type, "float") {
		// A float is shown rounded, so it must be compared the same way.
		return "concat(" + col + ") = ?", text
	}
	if f.Type == "json" {
		return col + " = cast(? as json)", text
	}
	return col + " = ?", m.store(f, text)
}

func (m *mysqlDB) store(f Field, text string) any {
	if isBinary(f.Type) {
		return parseBinary(text)
	}
	return text
}

func (m *mysqlDB) emptyInsert(rel string) string { return "insert into " + rel + " () values ()" }

func (m *mysqlDB) tx(ctx context.Context, name string, write bool, fn func(querier) error) error {
	db, err := m.pool(name)
	if err != nil {
		return err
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

// editor allows several statements only when writing is allowed. A read-only
// connection also refuses writes after the user ends the transaction.
func (m *mysqlDB) editor(ctx context.Context, name string, write bool) (*sql.Conn, func(), error) {
	cfg := m.cfg.Clone()
	cfg.DBName, cfg.MultiStatements = name, write
	db, err := m.open(cfg)
	if err != nil {
		return nil, nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	var id int64
	err = conn.QueryRowContext(ctx, "select connection_id()").Scan(&id)
	if err == nil && !write {
		if _, err = conn.ExecContext(ctx, "set session transaction read only"); err == nil {
			_, err = conn.ExecContext(ctx, "start transaction read only")
		}
	}
	done := func() {
		discard(conn)
		db.Close()
		if ctx.Err() != nil { // closing the connection does not stop the statement
			if pool, err := m.pool(m.name); err == nil {
				kill, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				pool.ExecContext(kill, fmt.Sprintf("kill %d", id))
			}
		}
	}
	if err != nil {
		done()
		return nil, nil, err
	}
	return conn, done, nil
}

func (m *mysqlDB) explain(text, kind string) string {
	switch {
	case kind == "Analyze" && m.maria:
		return "analyze " + text
	case kind == "Analyze":
		return "explain analyze " + text
	case m.maria || strings.HasPrefix(m.version, "5."):
		return "explain " + text
	default:
		return "explain format=tree " + text
	}
}

func (m *mysqlDB) affected(ctx context.Context, conn *sql.Conn) string {
	var n int64
	if conn.QueryRowContext(ctx, "select row_count()").Scan(&n) != nil || n < 0 {
		return "OK"
	}
	return fmt.Sprintf("OK · %d rows affected", n)
}
