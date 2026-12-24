package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	neturl "net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

// cassandraDB serves Apache Cassandra and compatible servers. Values travel as
// JSON text (toJson and fromJson), so every type can be shown and edited.
type cassandraDB struct {
	s        *gocql.Session
	host     string
	user     string
	keyspace string
	cluster  string
	product  string
	version  string

	// Cassandra has no OFFSET: remember where each page of a query ended.
	mu    sync.Mutex
	pages map[string][]byte
}

func openCassandra(ctx context.Context, url string, timeout time.Duration) (*cassandraDB, error) {
	// Split the hosts out first: net/url accepts only one.
	m := multiHost.FindStringSubmatch(url)
	if m == nil {
		return nil, errors.New("the URL could not be read; expected cassandra://user:password@host:9042/keyspace. Special characters in the password must be percent-encoded")
	}
	u, err := neturl.Parse(m[1] + m[2] + "host" + m[4] + m[5])
	if err != nil {
		return nil, errors.New("the URL could not be read; special characters in the password must be percent-encoded")
	}
	q := u.Query()
	cfg := gocql.NewCluster(strings.Split(m[3], ",")...)
	cfg.Logger = quietLogger{}
	cfg.ConnectTimeout = 15 * time.Second
	cfg.Timeout, cfg.WriteTimeout = timeout, timeout
	cfg.NumConns = 2
	cfg.Consistency = gocql.LocalQuorum
	if c := q.Get("consistency"); c != "" {
		if err := cfg.Consistency.UnmarshalText([]byte(strings.ToUpper(c))); err != nil {
			return nil, err
		}
	}
	cfg.Keyspace = strings.Trim(u.Path, "/")
	if dc := q.Get("dc"); dc != "" {
		cfg.PoolConfig.HostSelectionPolicy = gocql.DCAwareRoundRobinPolicy(dc)
	}
	if name := u.User.Username(); name != "" {
		password, _ := u.User.Password()
		cfg.Authenticator = gocql.PasswordAuthenticator{Username: name, Password: password}
	}
	ca := q.Get("tls-ca")
	switch v := q.Get("tls"); {
	case ca == "" && (v == "" || v == "false"):
	case v == "skip-verify":
		cfg.SslOpts = &gocql.SslOptions{Config: &tls.Config{InsecureSkipVerify: true}}
	default:
		conf, err := trust(ca)
		if err != nil {
			return nil, err
		}
		cfg.SslOpts = &gocql.SslOptions{Config: conf, EnableHostVerification: true}
	}
	s, err := cfg.CreateSession()
	if err != nil {
		return nil, err
	}
	c := &cassandraDB{s: s, host: m[3], product: "Cassandra", user: u.User.Username(), keyspace: cfg.Keyspace, pages: map[string][]byte{}}
	if err := s.Query("select cluster_name, release_version from system.local").ScanContext(ctx, &c.cluster, &c.version); err != nil {
		s.Close()
		return nil, err
	}
	if c.cluster == "" {
		c.cluster = "cluster"
	}
	// Only ScyllaDB has this table. Its release_version is the Cassandra version it imitates.
	var scylla string
	if s.Query("select version from system.versions limit 1").ScanContext(ctx, &scylla) == nil {
		c.product, c.version = "ScyllaDB", scylla
	}
	return c, nil
}

// quietLogger keeps driver messages out of the status panel.
type quietLogger struct{}

func (quietLogger) Error(string, ...gocql.LogField)   {}
func (quietLogger) Warning(string, ...gocql.LogField) {}
func (quietLogger) Info(string, ...gocql.LogField)    {}
func (quietLogger) Debug(string, ...gocql.LogField)   {}

func (c *cassandraDB) Close() { c.s.Close() }

func (c *cassandraDB) Traits() Traits {
	rows := []string{"Browse", "Structure", "SQL", "Export", "Definition"}
	return Traits{
		ID: "cassandra", Lang: "CQL",
		Groups: []Group{
			{"tables", "Tables", "table"}, {"matviews", "Materialized views", "matview"},
			{"functions", "Functions", "function"}, {"types", "Types", "type"},
		},
		Tabs: map[string][]string{
			"": {"Overview", "SQL"}, "table": append(rows, "Info"), "matview": append(rows, "Info"),
			"function": {"Definition", "SQL"}, "type": {"Definition", "SQL"},
		},
		Editable: []string{"table"}, Ops: []string{"=", "<", ">", "<=", ">="}, Booleans: true,
		Template: "select * from {schema}.{table} limit 100;", Quote: `"`,
		Starter: "select cluster_name, release_version from system.local;", DefaultSchema: c.keyspace,
		Hint: "One statement at a time. Name tables as keyspace.table.",
	}
}

func (c *cassandraDB) all(ctx context.Context, stmt string, args ...any) ([]map[string]any, error) {
	return c.s.Query(stmt, args...).IterContext(ctx).SliceMap()
}

func (c *cassandraDB) Info(ctx context.Context) (*Info, error) {
	info := &Info{Product: c.product, Version: c.version, User: c.user, Host: c.host,
		Current: c.cluster, Databases: []string{c.cluster}, Counted: "tables"}
	if info.User == "" {
		info.User = "anonymous"
	}
	rows, err := c.all(ctx, "select keyspace_name from system_schema.tables")
	for _, r := range rows {
		if !cassandraSystem(r["keyspace_name"].(string)) {
			info.Tables++
		}
	}
	return info, err
}

func cassandraSystem(keyspace string) bool {
	return keyspace == "system" || strings.HasPrefix(keyspace, "system_") || strings.HasPrefix(keyspace, "dse_")
}

func (c *cassandraDB) Tree(ctx context.Context, _ string) (any, error) {
	spaces, err := c.all(ctx, "select keyspace_name from system_schema.keyspaces")
	if err != nil {
		return nil, err
	}
	byName := map[string]*Schema{}
	var names []string
	for _, s := range spaces {
		name := s["keyspace_name"].(string)
		if !cassandraSystem(name) || name == c.keyspace {
			byName[name] = &Schema{Name: name, Tables: []Object{}}
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, kind := range []struct {
		table, column string
		list          func(*Schema) *[]Object
	}{
		{"tables", "table_name", func(s *Schema) *[]Object { return &s.Tables }},
		{"views", "view_name", func(s *Schema) *[]Object { return &s.MatViews }},
		{"types", "type_name", func(s *Schema) *[]Object { return &s.Types }},
		{"functions", "function_name", func(s *Schema) *[]Object { return &s.Functions }},
	} {
		rows, err := c.all(ctx, "select keyspace_name, "+kind.column+" as name from system_schema."+kind.table)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if s := byName[r["keyspace_name"].(string)]; s != nil {
				list, o := kind.list(s), Object{Name: r["name"].(string)}
				if slices.ContainsFunc(*list, func(x Object) bool { return x.Name == o.Name }) {
					continue // an overloaded function
				}
				if kind.table == "types" || kind.table == "functions" {
					o.OID = o.Name
				}
				*list = append(*list, o)
			}
		}
	}
	out := []Schema{}
	for _, n := range names {
		out = append(out, *byName[n])
	}
	return out, nil
}

// fields returns the columns with the primary key first, as "select *" does.
func (c *cassandraDB) fields(ctx context.Context, t Target) ([]Field, []string, string, error) {
	rows, err := c.all(ctx, "select column_name, clustering_order, kind, position, type from system_schema.columns where keyspace_name = ? and table_name = ?", t.Schema, t.Table)
	if err != nil {
		return nil, nil, "", err
	}
	if len(rows) == 0 {
		return nil, nil, "", fmt.Errorf("no such table: %s.%s", t.Schema, t.Table)
	}
	rank := map[string]int{"partition_key": 0, "clustering": 1, "static": 2, "regular": 3}
	slices.SortStableFunc(rows, func(a, b map[string]any) int {
		if d := rank[a["kind"].(string)] - rank[b["kind"].(string)]; d != 0 {
			return d
		}
		if d := a["position"].(int) - b["position"].(int); d != 0 {
			return d
		}
		return strings.Compare(a["column_name"].(string), b["column_name"].(string))
	})
	var fields []Field
	var pk, partition, clustering []string
	for _, r := range rows {
		f := Field{Name: r["column_name"].(string), Type: r["type"].(string)}
		switch r["kind"] {
		case "partition_key":
			f.Comment = "partition key"
			partition = append(partition, f.Name)
		case "clustering":
			f.Comment = "clustering key, " + r["clustering_order"].(string)
			clustering = append(clustering, f.Name)
		case "static":
			f.Comment = "static: shared by the partition"
		}
		if r["kind"] == "partition_key" || r["kind"] == "clustering" {
			f.NotNull, f.Locked = true, true
			pk = append(pk, f.Name)
		}
		fields = append(fields, f)
	}
	def := "PRIMARY KEY (" + strings.Join(append([]string{"(" + strings.Join(partition, ", ") + ")"}, clustering...), ", ") + ")"
	return fields, pk, def, nil
}

func (c *cassandraDB) Structure(ctx context.Context, t Target) (any, error) {
	fields, pk, def, err := c.fields(ctx, t)
	if err != nil {
		return nil, err
	}
	out := newStructure()
	out.Columns, out.PK = fields, pk
	out.Constraints = append(out.Constraints, Constraint{"primary key", def})
	indexes, err := c.all(ctx, "select index_name, kind, options from system_schema.indexes where keyspace_name = ? and table_name = ?", t.Schema, t.Table)
	if err != nil {
		return nil, err
	}
	for _, i := range indexes {
		options, _ := json.Marshal(i["options"])
		out.Indexes = append(out.Indexes, Index{Name: i["index_name"].(string), Def: fmt.Sprint(i["kind"], " ", string(options))})
	}
	table, column := "tables", "table_name"
	if t.Kind == "matview" {
		table, column = "views", "view_name"
	}
	stats, err := c.all(ctx, "select comment, compaction, compression, default_time_to_live, gc_grace_seconds from system_schema."+table+
		" where keyspace_name = ? and "+column+" = ?", t.Schema, t.Table)
	if err != nil || len(stats) == 0 {
		return out, err
	}
	for _, name := range []string{"comment", "compaction", "compression", "default_time_to_live", "gc_grace_seconds"} {
		v := stats[0][name]
		if _, ok := v.(map[string]string); ok {
			b, _ := json.Marshal(v)
			v = string(b)
		}
		out.Stats = append(out.Stats, [2]any{name, v})
	}
	return out, nil
}

func (c *cassandraDB) Diagram(context.Context, string, string) (any, error) {
	return nil, errors.New("Cassandra tables have no relations to draw")
}

func (c *cassandraDB) Definition(ctx context.Context, t Target, oid string) (any, error) {
	what, name := "table", t.Table
	switch t.Kind {
	case "matview":
		what = "materialized view"
	case "type", "function":
		what, name = t.Kind, oid
	}
	rows, err := c.all(ctx, "describe "+what+" "+cql(t.Schema)+"."+cql(name)) // Cassandra 4.0 and later
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		s, _ := r["create_statement"].(string)
		out = append(out, s)
	}
	return strings.Join(out, "\n\n"), nil
}

// ---------- browsing ----------

func cql(name string) string { return quoteWith(`"`, name) }

func (t Target) cql() string { return cql(t.Schema) + "." + cql(t.Table) }

var cqlScalar = regexp.MustCompile(`^(ascii|bigint|blob|boolean|counter|date|decimal|double|duration|float|inet|int|smallint|text|time|timestamp|timeuuid|tinyint|uuid|varchar|varint)$`)

// cqlJSON turns text from the UI into JSON for fromJson. Cassandra accepts
// every scalar as a JSON string; collections are typed as JSON already.
func cqlJSON(f Field, text *string) (string, error) {
	if text == nil {
		return "null", nil
	}
	if cqlScalar.MatchString(f.Type) {
		b, err := json.Marshal(*text)
		return string(b), err
	}
	if !json.Valid([]byte(*text)) {
		return "", fmt.Errorf("%s is a %s: write it as JSON, such as %s", f.Name, f.Type,
			map[bool]string{true: `{"key": "value"}`, false: `["a", "b"]`}[strings.Contains(f.Type, "map<")])
	}
	return *text, nil
}

// cqlCell reverses it: JSON strings lose their quotes.
func cqlCell(v *string) any {
	if v == nil || *v == "null" {
		return nil
	}
	if strings.HasPrefix(*v, `"`) {
		var s string
		if json.Unmarshal([]byte(*v), &s) == nil {
			return s
		}
	}
	return *v
}

func cqlFilters(filters []filter, fields []Field) (string, []any, error) {
	var conds []string
	var args []any
	for _, f := range filters {
		i := slices.IndexFunc(fields, func(x Field) bool { return x.Name == f.Column })
		if i < 0 || !slices.Contains([]string{"=", "<", ">", "<=", ">="}, f.Op) {
			return "", nil, fmt.Errorf("bad filter on %q", f.Column)
		}
		v, err := cqlJSON(fields[i], &f.Value)
		if err != nil {
			return "", nil, err
		}
		conds = append(conds, cql(f.Column)+" "+f.Op+" fromJson(?)")
		args = append(args, v)
	}
	if len(conds) == 0 {
		return "", nil, nil
	}
	return " where " + strings.Join(conds, " and ") + " allow filtering", args, nil
}

func cqlSelect(fields []Field) string {
	list := make([]string, len(fields))
	for i, f := range fields {
		list[i] = "toJson(" + cql(f.Name) + ")"
	}
	return "select " + strings.Join(list, ", ")
}

func cqlScan(iter *gocql.Iter, n int) []any {
	raw, dest := make([]*string, n), make([]any, n)
	for i := range raw {
		dest[i] = &raw[i]
	}
	if !iter.Scan(dest...) {
		return nil
	}
	row := make([]any, n)
	for i, v := range raw {
		row[i] = cqlCell(v)
	}
	return row
}

// read returns up to max rows after a paging state, and the state that follows.
func (c *cassandraDB) read(ctx context.Context, stmt string, args []any, n, max int, state []byte) (rows [][]any, next []byte, err error) {
	rows = [][]any{}
	for {
		iter := c.s.Query(stmt, args...).PageSize(max - len(rows)).PageState(state).IterContext(ctx)
		next = iter.PageState()
		for range iter.NumRows() {
			if row := cqlScan(iter, n); row != nil {
				rows = append(rows, row)
			}
		}
		if err := iter.Close(); err != nil {
			return nil, nil, err
		}
		// With filters, a page may come back short or empty before the end.
		if state = next; len(next) == 0 || len(rows) >= max {
			return rows, next, nil
		}
	}
}

func (c *cassandraDB) Rows(ctx context.Context, t Target, q RowQuery) (*Page, error) {
	fields, pk, _, err := c.fields(ctx, t)
	if err != nil {
		return nil, err
	}
	where, args, err := cqlFilters(q.Filters, fields)
	if err != nil {
		return nil, err
	}
	stmt := cqlSelect(fields) + " from " + t.cql() + where
	id := func(offset int) string { return fmt.Sprintf("%s\x00%q\x00%d", stmt, args, offset) }

	// Start from the nearest page already visited, and walk from there.
	at, state := 0, []byte(nil)
	c.mu.Lock()
	for o := q.Offset; o > 0; o-- {
		if s := c.pages[id(o)]; s != nil {
			at, state = o, s
			break
		}
	}
	c.mu.Unlock()
	page := &Page{Offset: q.Offset, Limit: q.Limit, PK: pk, Rows: [][]any{}}
	for _, f := range fields {
		page.Columns = append(page.Columns, Column{f.Name, f.Type})
	}
	for at < q.Offset {
		rows, next, err := c.read(ctx, stmt, args, len(fields), min(1000, q.Offset-at), state)
		if err != nil {
			return nil, err
		}
		at, state = at+len(rows), next
		if len(next) == 0 {
			page.count(int64(at), true)
			return page, nil // past the end
		}
	}
	rows, next, err := c.read(ctx, stmt, args, len(fields), q.Limit, state)
	if err != nil {
		return nil, err
	}
	page.Rows = clipRows(rows)
	if len(next) == 0 {
		page.count(int64(q.Offset+len(rows)), true)
		return page, nil
	}
	c.mu.Lock()
	if len(c.pages) > 1000 {
		clear(c.pages)
	}
	c.pages[id(q.Offset+len(rows))] = next
	c.mu.Unlock()
	page.More = true // counting would scan the whole cluster
	return page, nil
}

func (c *cassandraDB) keyWhere(fields []Field, pk []string, key map[string]*string) (string, []any, error) {
	var conds []string
	var args []any
	for _, name := range pk {
		if key[name] == nil {
			return "", nil, fmt.Errorf("missing key column %q", name)
		}
		i := slices.IndexFunc(fields, func(f Field) bool { return f.Name == name })
		v, err := cqlJSON(fields[i], key[name])
		if err != nil {
			return "", nil, err
		}
		conds = append(conds, cql(name)+" = fromJson(?)")
		args = append(args, v)
	}
	return " where " + strings.Join(conds, " and "), args, nil
}

func (c *cassandraDB) Row(ctx context.Context, t Target, key map[string]*string) (*Result, error) {
	fields, pk, _, err := c.fields(ctx, t)
	if err != nil {
		return nil, err
	}
	where, args, err := c.keyWhere(fields, pk, key)
	if err != nil {
		return nil, err
	}
	rows, _, err := c.read(ctx, cqlSelect(fields)+" from "+t.cql()+where, args, len(fields), 1, nil)
	if err == nil && len(rows) == 0 {
		err = errors.New("row not found")
	}
	res := &Result{Rows: rows}
	for _, f := range fields {
		res.Columns = append(res.Columns, Column{f.Name, f.Type})
	}
	return res, err
}

// Change sends one logged batch, which Cassandra applies completely or not at
// all. Its writes never check for existing rows, so that is done first.
func (c *cassandraDB) Change(ctx context.Context, t Target, changes []rowChange) error {
	fields, pk, _, err := c.fields(ctx, t)
	if err != nil {
		return err
	}
	batch := c.s.Batch(gocql.LoggedBatch)
	for _, ch := range changes {
		key := ch.Key
		if ch.Action == "insert" {
			key = ch.Values
		}
		where, keyArgs, err := c.keyWhere(fields, pk, key)
		if err != nil {
			return err
		}
		found, _, err := c.read(ctx, "select toJson("+cql(pk[0])+") from "+t.cql()+where, keyArgs, 1, 1, nil)
		if err != nil {
			return err
		}
		if exists := len(found) > 0; exists == (ch.Action == "insert") {
			return fmt.Errorf("could not %s row, nothing was saved: %s", ch.Action,
				map[bool]string{true: "a row with this key already exists", false: "the row no longer exists"}[exists])
		}
		var cols, marks, sets []string
		var args []any
		for _, f := range fields {
			v, ok := ch.Values[f.Name]
			if !ok {
				continue
			}
			if ch.Action == "update" && f.Locked {
				return fmt.Errorf("%s is part of the primary key and cannot be changed", f.Name)
			}
			arg, err := cqlJSON(f, v)
			if err != nil {
				return err
			}
			cols, marks = append(cols, cql(f.Name)), append(marks, "fromJson(?)")
			sets, args = append(sets, cql(f.Name)+" = fromJson(?)"), append(args, arg)
		}
		switch ch.Action {
		case "insert":
			batch.Query(fmt.Sprintf("insert into %s (%s) values (%s)", t.cql(), strings.Join(cols, ", "), strings.Join(marks, ", ")), args...)
		case "update":
			if len(sets) > 0 {
				batch.Query("update "+t.cql()+" set "+strings.Join(sets, ", ")+where, append(args, keyArgs...)...)
			}
		case "delete":
			batch.Query("delete from "+t.cql()+where, keyArgs...)
		default:
			return errors.New("unknown action")
		}
	}
	c.mu.Lock()
	clear(c.pages) // page boundaries may have moved
	c.mu.Unlock()
	if batch.Size() == 0 {
		return nil
	}
	if err := batch.ExecContext(ctx); err != nil {
		return fmt.Errorf("could not save: %w", err)
	}
	return nil
}

func (c *cassandraDB) Export(ctx context.Context, t Target, q RowQuery, out *download) error {
	fields, _, _, err := c.fields(ctx, t)
	if err != nil {
		return err
	}
	where, args, err := cqlFilters(q.Filters, fields)
	if err != nil {
		return err
	}
	stmt, n := cqlSelect(fields), len(fields)
	if out.asJSON {
		stmt, n = "select json *", 1
	}
	iter := c.s.Query(stmt+" from "+t.cql()+where, args...).PageSize(1000).IterContext(ctx)
	names := make([]string, len(fields))
	for i, f := range fields {
		names[i] = f.Name
	}
	started := false
	for {
		row := cqlScan(iter, n)
		if row == nil {
			break
		}
		if !started { // so that a refused query is still reported as text
			out.begin(names)
			started = true
		}
		if out.asJSON {
			err = out.raw([]byte(row[0].(string)))
		} else {
			err = out.row(row)
		}
		if err != nil {
			iter.Close()
			return err
		}
	}
	if err := iter.Close(); err != nil {
		return err
	}
	if !started {
		out.begin(names)
	}
	return nil
}

// ---------- CQL editor ----------

var cqlComment = regexp.MustCompile(`(?s)^(\s+|--[^\n]*(\n|$)|//[^\n]*(\n|$)|/\*.*?\*/)+`)

func (c *cassandraDB) Query(ctx context.Context, _, text string, mode queryMode) (*Result, error) {
	body := cqlComment.ReplaceAllString(text, "")
	word := strings.ToLower(body[:len(body)-len(strings.TrimLeft(body, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"))])
	switch word {
	case "":
		return nil, errors.New("type a CQL statement")
	case "use":
		return nil, errors.New("USE has no effect here: name tables as keyspace.table")
	case "select", "describe", "desc", "list":
	default:
		// Cassandra has no read-only transactions, so only reading statements pass.
		if !mode.Write {
			return nil, fmt.Errorf("read-only mode: %s is not allowed", strings.ToUpper(word))
		}
	}
	iter := c.s.Query(text).PageSize(sqlCap).IterContext(ctx)
	res := &Result{Rows: [][]any{}, Command: "OK"}
	var sizes []int // a tuple is scanned as one value per element
	total := 0
	for _, col := range iter.Columns() {
		res.Columns = append(res.Columns, Column{col.Name, cqlTypes[col.TypeInfo.Type()]})
		n := 1
		if tuple, ok := col.TypeInfo.(gocql.TupleTypeInfo); ok {
			n = len(tuple.Elems)
		}
		sizes = append(sizes, n)
		total += n
	}
	for total > 0 {
		cells, dest := make([]cqlValue, total), make([]any, total)
		for i := range cells {
			dest[i] = &cells[i]
		}
		if len(res.Rows) == sqlCap {
			res.Truncated = iter.Scan(dest...)
			break
		}
		if !iter.Scan(dest...) {
			break
		}
		row, at := make([]any, len(sizes)), 0
		for i, n := range sizes {
			if n == 1 {
				if cells[at].text != nil {
					row[i] = clip([]byte(*cells[at].text), cellLimit*10)
				}
			} else {
				var parts []string
				for _, cell := range cells[at : at+n] {
					if cell.text == nil {
						parts = append(parts, "null")
					} else {
						parts = append(parts, *cell.text)
					}
				}
				row[i] = "(" + strings.Join(parts, ", ") + ")"
			}
			at += n
		}
		res.Rows = append(res.Rows, row)
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	if total > 0 {
		res.Command = fmt.Sprintf("%d rows", len(res.Rows))
	} else {
		c.mu.Lock()
		clear(c.pages)
		c.mu.Unlock()
	}
	return res, nil
}

var cqlTypes = map[gocql.Type]string{
	gocql.TypeAscii: "ascii", gocql.TypeBigInt: "bigint", gocql.TypeBlob: "blob", gocql.TypeBoolean: "boolean",
	gocql.TypeCounter: "counter", gocql.TypeDecimal: "decimal", gocql.TypeDouble: "double", gocql.TypeFloat: "float",
	gocql.TypeInt: "int", gocql.TypeText: "text", gocql.TypeTimestamp: "timestamp", gocql.TypeUUID: "uuid",
	gocql.TypeVarchar: "text", gocql.TypeVarint: "varint", gocql.TypeTimeUUID: "timeuuid", gocql.TypeInet: "inet",
	gocql.TypeDate: "date", gocql.TypeTime: "time", gocql.TypeSmallInt: "smallint", gocql.TypeTinyInt: "tinyint",
	gocql.TypeDuration: "duration", gocql.TypeList: "list", gocql.TypeMap: "map", gocql.TypeSet: "set",
	gocql.TypeUDT: "type", gocql.TypeTuple: "tuple",
}

// cqlValue receives any type as text, keeping NULL apart from zero.
type cqlValue struct{ text *string }

func (v *cqlValue) UnmarshalCQL(info gocql.TypeInfo, data []byte) error {
	v.text = nil
	if data == nil {
		return nil
	}
	dest := reflect.New(reflect.TypeOf(info.Zero()))
	if err := gocql.Unmarshal(info, data, dest.Interface()); err != nil {
		return err
	}
	v.text = ptr(cqlFormat(info.Type(), dest.Elem(), false))
	return nil
}

func cqlFormat(typ gocql.Type, v reflect.Value, nested bool) string {
	switch x := v.Interface().(type) {
	case string:
		if nested {
			return strconv.Quote(x)
		}
		return x
	case []byte:
		return "0x" + fmt.Sprintf("%x", x)
	case time.Time:
		if typ == gocql.TypeDate {
			return x.Format("2006-01-02")
		}
		return x.UTC().Format("2006-01-02 15:04:05.000Z")
	case time.Duration:
		return time.Time{}.Add(x).Format("15:04:05.999999999")
	case gocql.Duration:
		return fmt.Sprintf("%dmo%dd%dns", x.Months, x.Days, x.Nanoseconds)
	case *big.Int:
		return x.String()
	case net.IP:
		return x.String()
	case fmt.Stringer:
		return x.String()
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return "null"
		}
		return cqlFormat(gocql.TypeCustom, v.Elem(), nested)
	case reflect.Slice, reflect.Array:
		parts := make([]string, v.Len())
		for i := range parts {
			parts[i] = cqlFormat(gocql.TypeCustom, v.Index(i), true)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case reflect.Map:
		var parts []string
		for _, k := range v.MapKeys() {
			parts = append(parts, cqlFormat(gocql.TypeCustom, k, true)+": "+cqlFormat(gocql.TypeCustom, v.MapIndex(k), true))
		}
		slices.Sort(parts)
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return fmt.Sprint(v.Interface())
}
