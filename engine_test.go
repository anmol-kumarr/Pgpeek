package main

// Every engine is tested through the HTTP API against a real server. SQLite
// always runs. The others run when their variable names a server you can spare:
//
//	PGPEEK_TEST_POSTGRES, PGPEEK_TEST_MYSQL, PGPEEK_TEST_REDIS,
//	PGPEEK_TEST_MONGODB, PGPEEK_TEST_CASSANDRA
//
// and for their variants PGPEEK_TEST_MARIADB, _VALKEY, _REDIS_CLUSTER,
// _MONGODB_RS (a replica set) and _SCYLLA.
//
// The tests drop and recreate a schema, database or keyspace named
// pgpeek_test, and keys starting with pgpeek_test.

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type client struct {
	t      *testing.T
	srv    *httptest.Server
	db     string
	schema string
}

type M = map[string]any

func connect(t *testing.T, dsn string, write bool) *client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := openEngine(ctx, dsn, write, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	info, err := db.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(guard(newAPI(db, info, write, 20*time.Second, fstest.MapFS{})))
	t.Cleanup(func() { srv.Close(); db.Close() })
	return &client{t: t, srv: srv, db: info.Current}
}

func server(t *testing.T, name string) string {
	dsn := os.Getenv("PGPEEK_TEST_" + name)
	if dsn == "" {
		t.Skip("PGPEEK_TEST_" + name + " is not set")
	}
	return dsn
}

func (c *client) call(path string, params url.Values, body any) (int, []byte) {
	c.t.Helper()
	method, rd := "GET", io.Reader(nil)
	if body != nil {
		b, _ := json.Marshal(body)
		method, rd = "POST", bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.srv.URL+"/api/"+path+"?"+params.Encode(), rd)
	req.Header.Set("X-Pgpeek", "1")
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, out
}

func (c *client) get(out any, path string, params url.Values, body any) {
	c.t.Helper()
	code, b := c.call(path, params, body)
	if code != 200 {
		c.t.Fatalf("%s %v %v: %s", path, params, body, b)
	}
	if err := json.Unmarshal(b, out); err != nil {
		c.t.Fatalf("%s: %v in %s", path, err, b)
	}
}

func (c *client) run(sql string) *Result {
	c.t.Helper()
	var r Result
	c.get(&r, "query", nil, M{"db": c.db, "sql": sql})
	return &r
}

func (c *client) refuse(sql, want string) {
	c.t.Helper()
	code, b := c.call("query", nil, M{"db": c.db, "sql": sql})
	if code == 200 || !strings.Contains(strings.ToLower(string(b)), strings.ToLower(want)) {
		c.t.Errorf("%q should fail with %q, got %d %s", sql, want, code, b)
	}
}

func (c *client) params(table, kind string, extra ...string) url.Values {
	v := url.Values{"db": {c.db}, "schema": {c.schema}, "table": {table}, "kind": {kind}}
	for i := 0; i < len(extra); i += 2 {
		v.Set(extra[i], extra[i+1])
	}
	return v
}

type grid struct {
	Page
	t *testing.T
}

func (c *client) rows(table, kind string, extra ...string) grid {
	c.t.Helper()
	var p Page
	c.get(&p, "rows", c.params(table, kind, extra...), nil)
	return grid{p, c.t}
}

// col returns one column, with nil shown as "NULL".
func (g grid) col(name string) string {
	g.t.Helper()
	for i, c := range g.Columns {
		if c.Name == name {
			var out []string
			for _, r := range g.Rows {
				switch v := r[i].(type) {
				case nil:
					out = append(out, "NULL")
				case string:
					out = append(out, v)
				default:
					out = append(out, "CLIPPED")
				}
			}
			return strings.Join(out, ",")
		}
	}
	g.t.Fatalf("no column %q in %v", name, g.Columns)
	return ""
}

func (c *client) change(table, kind string, changes ...M) (string, map[string]any) {
	c.t.Helper()
	code, b := c.call("change", nil, M{"db": c.db, "schema": c.schema, "table": table, "kind": kind, "changes": changes})
	if code == 200 {
		return "", nil
	}
	var out map[string]any
	json.Unmarshal(b, &out)
	return out["error"].(string), out
}

func (c *client) save(table, kind string, changes ...M) {
	c.t.Helper()
	if msg, _ := c.change(table, kind, changes...); msg != "" {
		c.t.Fatalf("change %v: %s", changes, msg)
	}
}

func (c *client) reject(want, table, kind string, changes ...M) {
	c.t.Helper()
	if msg, _ := c.change(table, kind, changes...); !strings.Contains(strings.ToLower(msg), strings.ToLower(want)) {
		c.t.Errorf("change %v should fail with %q, got %q", changes, want, msg)
	}
}

func (c *client) structure(table, kind string) Structure {
	c.t.Helper()
	var s struct {
		Structure
		Stats any `json:"stats"`
	}
	c.get(&s, "structure", c.params(table, kind), nil)
	return s.Structure
}

func eq(t *testing.T, what string, got, want any) {
	t.Helper()
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if string(g) != string(w) {
		t.Errorf("%s: got %s, want %s", what, g, w)
	}
}

func filters(f ...string) string {
	var out []filter
	for i := 0; i < len(f); i += 3 {
		out = append(out, filter{f[i], f[i+1], f[i+2]})
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func update(name, v string, values M) M {
	return M{"action": "update", "key": M{name: v}, "values": values}
}
func remove(name, v string) M { return M{"action": "delete", "key": M{name: v}} }
func insert(values M) M       { return M{"action": "insert", "values": values} }

func (c *client) export(table, kind, format string, extra ...string) string {
	c.t.Helper()
	code, b := c.call("export", c.params(table, kind, append(extra, "format", format)...), nil)
	if code != 200 {
		c.t.Fatalf("export: %s", b)
	}
	return string(b)
}

// ---------- SQL engines ----------

// sqlSuite covers what the three SQL engines share. The schema must hold:
// people(id pk, name, age, note) with Ann 30, Bob 40, Cid NULL; and
// orders(id pk, person_id -> people).
func sqlSuite(t *testing.T, c *client) {
	g := c.rows("people", "table")
	eq(t, "names", g.col("name"), "Ann,Bob,Cid")
	eq(t, "ages", g.col("age"), "30,40,NULL")
	eq(t, "pk", g.PK, []string{"id"})
	eq(t, "total", g.Total, 3)
	eq(t, "exact", g.Exact, true)

	g = c.rows("people", "table", "limit", "2")
	eq(t, "more", g.More, true)
	g = c.rows("people", "table", "limit", "2", "offset", "2")
	eq(t, "page 2", g.col("name"), "Cid")
	eq(t, "no more", g.More, false)

	eq(t, "sort is numeric", c.rows("people", "table", "sort", "id", "dir", "desc").col("id"), "3,2,1")
	eq(t, "filter =", c.rows("people", "table", "filters", filters("age", "=", "40")).col("name"), "Bob")
	eq(t, "filter >", c.rows("people", "table", "filters", filters("age", ">", "9")).col("name"), "Ann,Bob")
	eq(t, "filter like", c.rows("people", "table", "filters", filters("name", "like", "%b")).col("name"), "Bob")
	eq(t, "filter null", c.rows("people", "table", "filters", filters("age", "is null", "")).col("name"), "Cid")
	eq(t, "two filters", c.rows("people", "table", "filters", filters("age", ">", "9", "name", "!=", "Ann")).col("name"), "Bob")
	eq(t, "search", c.rows("people", "table", "search", "an").col("name"), "Ann")
	eq(t, "search a number", c.rows("people", "table", "search", "40").col("name"), "Bob")
	eq(t, "wildcards are literal", len(c.rows("people", "table", "search", "%").Rows), 0)
	if code, _ := c.call("rows", c.params("people", "table", "filters", filters(`x" or 1=1 --`, "=", "1")), nil); code == 200 {
		t.Error("a filter on an unknown column must be refused")
	}

	// Edits, and their atomicity.
	odd := `it's "odd" \ ` + "`%_ é 😀\nline"
	c.save("people", "table", update("id", "1", M{"name": odd, "age": nil}), remove("id", "3"), insert(M{"id": "4", "name": "Dee"}))
	g = c.rows("people", "table")
	eq(t, "after edits", g.col("name"), odd+",Bob,Dee")
	eq(t, "null was saved", g.col("age"), "NULL,40,NULL")
	eq(t, "filter odd text", c.rows("people", "table", "filters", filters("name", "=", odd)).col("id"), "1")
	c.reject("nothing was saved", "people", "table", update("id", "2", M{"name": "changed"}), update("id", "99", M{"name": "x"}))
	c.reject("nothing was saved", "people", "table", update("id", "2", M{"name": "changed"}), insert(M{"id": "1", "name": "dup"}))
	eq(t, "rolled back", c.rows("people", "table", "filters", filters("id", "=", "2")).col("name"), "Bob")
	c.save("people", "table", update("id", "2", M{"name": "Bob"})) // no actual change
	c.save("people", "table", update("id", "1", M{"name": "Ann", "age": "30"}))

	// Long values are clipped in the grid and whole in /row.
	long := strings.Repeat("é", 1000)
	c.save("people", "table", update("id", "1", M{"note": long}))
	eq(t, "clipped", strings.HasPrefix(c.rows("people", "table").col("note"), "CLIPPED"), true)
	var full Result
	c.get(&full, "row", c.params("people", "table", "key", `{"id":"1"}`), nil)
	eq(t, "whole value", full.Rows[0][3], long)

	s := c.structure("orders", "table")
	eq(t, "fk", []any{s.FKs[0].Columns, s.FKs[0].Table, s.FKs[0].RefColumns}, []any{[]string{"person_id"}, "people", []string{"id"}})
	eq(t, "referenced by", strings.Contains(c.structure("people", "table").ReferencedBy[0].From, "orders"), true)
	var d Diagram
	c.get(&d, "diagram", url.Values{"db": {c.db}, "schema": {c.schema}}, nil)
	eq(t, "diagram", d.Links, []DiagramLink{{"orders", "people", "person_id"}})
	eq(t, "diagram tables", len(d.Tables) >= 2, true)

	rec, err := csv.NewReader(strings.NewReader(c.export("people", "table", "csv"))).ReadAll()
	eq(t, "csv", []any{err, len(rec), rec[0]}, []any{nil, 4, []string{"id", "name", "age", "note"}})
	var objects []M
	if err := json.Unmarshal([]byte(c.export("people", "table", "json", "filters", filters("id", "=", "2"))), &objects); err != nil {
		t.Error(err)
	}
	eq(t, "json", objects, []M{{"id": 2, "name": "Bob", "age": 40, "note": nil}})

	c.refuse("select * from nope_nope", "nope_nope")
	var plan Result
	c.get(&plan, "query", nil, M{"db": c.db, "sql": "select 1", "explain": "Explain"})
	eq(t, "plan", len(plan.Rows) > 0, true)
}

func names(objects []Object) (out []string) {
	for _, o := range objects {
		out = append(out, o.Name)
	}
	return
}

func (c *client) tree(schema string) Schema {
	c.t.Helper()
	var all []Schema
	c.get(&all, "tree", url.Values{"db": {c.db}}, nil)
	for _, s := range all {
		if s.Name == schema {
			return s
		}
	}
	c.t.Fatalf("no schema %q", schema)
	return Schema{}
}

func TestPostgres(t *testing.T) {
	dsn := server(t, "POSTGRES")
	c := connect(t, dsn, true)
	c.schema = "pgpeek_test"
	c.run(`drop schema if exists pgpeek_test cascade; create schema pgpeek_test; set search_path = pgpeek_test;
	  create table people (id int primary key, name text not null, age int, note text);
	  create table orders (id int primary key, person_id int references people);
	  create view adults as select * from people where age > 35;
	  insert into people values (1, 'Ann', 30), (2, 'Bob', 40), (3, 'Cid', null)`)
	sqlSuite(t, c)
	eq(t, "tree", names(c.tree(c.schema).Tables), []string{"orders", "people"})
	eq(t, "view", c.rows("adults", "view").col("name"), "Bob")
	var plan Result
	c.get(&plan, "query", nil, M{"db": c.db, "sql": "delete from pgpeek_test.people returning 1", "explain": "Explain"})
	if code, _ := c.call("query", nil, M{"db": c.db, "sql": "delete from pgpeek_test.people", "explain": "Analyze"}); code == 200 {
		t.Error("analyzing a delete must fail")
	}
	eq(t, "nothing deleted", len(c.rows("people", "table").Rows), 3)

	ro := connect(t, dsn, false)
	ro.schema = c.schema
	ro.refuse("delete from pgpeek_test.people", "read-only")
	ro.reject("read-only mode", "people", "table", remove("id", "1"))
}

func TestMySQL(t *testing.T)   { testMySQL(t, server(t, "MYSQL")) }
func TestMariaDB(t *testing.T) { testMySQL(t, server(t, "MARIADB")) }

func testMySQL(t *testing.T, dsn string) {
	c := connect(t, dsn, true)
	c.run("drop database if exists pgpeek_test; create database pgpeek_test")
	c.db, c.schema = "pgpeek_test", "pgpeek_test"
	c.run("create table people (id int primary key, name varchar(100) not null, age int, note text);" +
		"create table orders (id int primary key auto_increment, person_id int, constraint fk_person foreign key (person_id) references people (id));" +
		"create view adults as select * from people where age > 35;" +
		"create function twice(n int) returns int deterministic return n * 2;" +
		"create trigger stamp before insert on orders for each row set new.id = new.id;" +
		"insert into people (id, name, age) values (1, 'Ann', 30), (2, 'Bob', 40), (3, 'Cid', null)")
	sqlSuite(t, c)
	tree := c.tree("pgpeek_test")
	eq(t, "tree", []any{names(tree.Tables), names(tree.Views), names(tree.Functions), names(tree.Triggers)},
		[]any{[]string{"orders", "people"}, []string{"adults"}, []string{"twice"}, []string{"stamp"}})
	for kind, p := range map[string]url.Values{
		"create table": c.params("people", "table"), "view": c.params("adults", "view"),
		"n * 2": c.params("", "function", "oid", "function:twice"), "trigger": c.params("stamp", "trigger"),
	} {
		var def string
		c.get(&def, "definition", p, nil)
		if !strings.Contains(strings.ToLower(def), kind) {
			t.Errorf("definition of %s: %s", kind, def)
		}
	}

	c.run("create table kinds (id binary(16) primary key, f float, d double, n decimal(20,10), big bigint unsigned, b bit(9), raw_bytes blob," +
		"at datetime(6), day date, j json, e enum('x','it''s'), up varchar(20) generated always as (upper(e)) stored)")
	id := "0x00112233445566778899AABBCCDDEEFF"
	row := M{"id": id, "f": "0.1", "d": "1.5e300", "n": "1234567890.0123456789", "big": "18446744073709551615", "b": "0x0101",
		"raw_bytes": "0xFF00", "at": "2024-02-29 10:11:12.123456", "day": "2024-02-29", "j": `{"a": [1, 2]}`, "e": "it's"}
	c.save("kinds", "table", insert(row))
	g := c.rows("kinds", "table")
	for name, want := range row {
		if name == "d" {
			want = "1.5e+300"
		}
		eq(t, name, g.col(name), want)
	}
	eq(t, "generated", g.col("up"), "IT'S")
	c.save("kinds", "table", update("id", id, M{"raw_bytes": "plain", "e": "x"}))
	eq(t, "binary key and value", c.rows("kinds", "table", "filters", filters("id", "=", id)).col("raw_bytes"), "plain")
	eq(t, "filter float", len(c.rows("kinds", "table", "filters", filters("f", "=", "0.1")).Rows), 1)
	eq(t, "enum", c.structure("kinds", "table").Columns[10].Enum, []string{"x", "it's"})
	c.save("orders", "table", insert(M{}), insert(M{}))
	eq(t, "auto increment", c.rows("orders", "table").col("id"), "1,2")

	r := c.run("update people set age = 1 where id < 3; update people set age = 2 where id = 1")
	eq(t, "command", r.Command, "OK · 1 rows affected")
	c.refuse("select 1; bad sql here", "syntax")

	ro := connect(t, dsn, false)
	ro.db, ro.schema = c.db, c.schema
	for _, sql := range []string{"delete from people", "drop table people", "truncate people", "create table z (id int)", "select 1; delete from people", "commit; delete from people"} {
		ro.refuse(sql, "e")
	}
	eq(t, "nothing deleted", len(ro.rows("people", "table").Rows), 3)
	if code, _ := c.call("query", nil, M{"db": c.db, "sql": "delete from people", "explain": "Analyze"}); code == 200 {
		eq(t, "analyze deleted nothing", len(c.rows("people", "table").Rows), 3)
	}
}

func TestSQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "with space?&#.db")
	if _, err := openEngine(context.Background(), path, true, time.Second); err == nil {
		t.Fatal("a missing file must be an error")
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := connect(t, "sqlite:"+path, true)
	c.schema = "main"
	c.run(`create table people (id integer primary key, name text not null, age int, note text);
	  create table orders (id integer primary key, person_id int references people);
	  create view adults as select * from people where age > 35;
	  create trigger keep before delete on people when old.name = 'Keep' begin select raise(abort, 'kept'); end;
	  insert into people values (1, 'Ann', 30, null), (2, 'Bob', 40, null), (3, 'Cid', null, null)`)
	sqlSuite(t, c)
	tree := c.tree("main")
	eq(t, "tree", []any{names(tree.Tables), names(tree.Views), names(tree.Triggers)}, []any{[]string{"orders", "people"}, []string{"adults"}, []string{"keep"}})
	c.save("orders", "table", insert(M{"person_id": "1"}))
	c.reject("foreign key", "people", "table", remove("id", "1"))

	c.run(`create table kinds (k blob primary key, any_value, day date, at datetime, r real, u uuid);
	  insert into kinds values (x'00ff', 5, '2024-02-29', '2024-02-29T10:11:12Z', 0.1, x'abcd'), ('text', 'five', 7, null, 2, 'u')`)
	g := c.rows("kinds", "table", "sort", "r")
	eq(t, "blob", g.col("k"), "0x00FF,text")
	eq(t, "dates stay as stored", g.col("day")+" "+g.col("at"), "2024-02-29,7 2024-02-29T10:11:12Z,NULL")
	c.save("kinds", "table", update("k", "0x00FF", M{"any_value": "6"}), update("k", "text", M{"any_value": "six", "u": "0x01"}))
	r := c.run("select typeof(any_value), any_value, typeof(u) from kinds order by r")
	eq(t, "types survive", r.Rows, [][]any{{"integer", "6", "blob"}, {"text", "six", "blob"}})
	eq(t, "command", c.run("update people set age = 1; update people set age = 2 where id = 1").Command, "OK · 4 rows affected")

	ro := connect(t, path, false)
	ro.schema = "main"
	for _, sql := range []string{"delete from people", "drop table people", "pragma query_only = 0; delete from people"} {
		ro.refuse(sql, "e")
	}
	eq(t, "nothing deleted", len(ro.rows("people", "table").Rows), 3)
	if code, _ := c.call("query", nil, M{"db": c.db, "sql": "select 1; delete from people", "explain": "Explain"}); code == 200 {
		t.Error("explain must not run a second statement")
	}
}

// ---------- Redis ----------

func TestRedis(t *testing.T)        { testRedis(t, server(t, "REDIS")) }
func TestRedisCluster(t *testing.T) { testRedis(t, server(t, "REDIS_CLUSTER")) }
func TestValkey(t *testing.T)       { testRedis(t, server(t, "VALKEY")) }

func testRedis(t *testing.T, dsn string) {
	c := connect(t, dsn, true)
	c.schema = "keys"
	old := c.export("pgpeek_test:*", "table", "csv")
	rec, _ := csv.NewReader(strings.NewReader(old)).ReadAll()
	for _, r := range rec[1:] {
		c.save("*", "table", remove("key", r[0]))
	}
	c.run(`SET pgpeek_test:s "hello world"
SET pgpeek_test:bin "\xff\x00"
SET pgpeek_test:t temp EX 1000
HSET pgpeek_test:h a 1 b 2
RPUSH pgpeek_test:l x y x z
SADD pgpeek_test:set one two
ZADD pgpeek_test:z 1.5 low 20 high
XADD pgpeek_test:st 1-1 name Ann`)

	group := "pgpeek_test:*"
	eq(t, "tree", strings.Contains(strings.Join(names(c.tree("keys").Tables), " "), group), true)
	g := c.rows(group, "table")
	eq(t, "types", g.col("type"), "string,hash,list,string,set,stream,string,zset")
	eq(t, "values", g.col("value"), "0xFF00,NULL,NULL,hello world,NULL,NULL,temp,NULL")
	eq(t, "sizes", g.col("size"), "2,2,4,11,2,1,4,2")
	eq(t, "search", c.rows(group, "table", "search", "TEST:H").col("key"), "pgpeek_test:h")
	eq(t, "paging", c.rows(group, "table", "limit", "2", "offset", "6").col("key"), "pgpeek_test:t,pgpeek_test:z")

	c.save(group, "table", update("key", "pgpeek_test:t", M{"value": "new"}))
	eq(t, "expiry survives an edit", c.rows(group, "table", "search", ":t").col("ttl") != "NULL", true)
	c.save(group, "table", update("key", "pgpeek_test:t", M{"ttl": nil}), update("key", "pgpeek_test:bin", M{"value": "0xFE"}))
	eq(t, "ttl removed", c.rows(group, "table", "search", ":t").col("ttl"), "NULL")
	eq(t, "binary edit", c.rows(group, "table", "search", ":bin").col("value"), "0xFE")
	c.save(group, "table", insert(M{"key": "pgpeek_test:n", "value": "1", "ttl": "50"}), remove("key", "pgpeek_test:t"))
	c.reject("already exists", group, "table", update("key", "pgpeek_test:s", M{"value": "changed"}), insert(M{"key": "pgpeek_test:n", "value": "2"}))
	c.reject("no longer exists", group, "table", update("key", "pgpeek_test:gone", M{"value": "x"}))
	c.reject("is a hash", group, "table", update("key", "pgpeek_test:h", M{"value": "x"}))
	c.reject("ttl", group, "table", update("key", "pgpeek_test:s", M{"ttl": "0"}))
	eq(t, "all or nothing", c.rows(group, "table", "search", ":s").col("value"), "hello world,NULL,NULL")

	h := "pgpeek_test:h"
	eq(t, "hash", c.rows(h, "key").col("value"), "1,2")
	c.save(h, "key", update("field", "a", M{"value": "10"}), remove("field", "b"), insert(M{"field": "c", "value": "3"}))
	c.reject("already exists", h, "key", insert(M{"field": "c", "value": "4"}))
	eq(t, "hash after", c.rows(h, "key").col("field")+" "+c.rows(h, "key").col("value"), "a,c 10,3")

	l := "pgpeek_test:l"
	at := func(action, i, v string, values M) M {
		return M{"action": action, "key": M{"index": i, "value": v}, "values": values}
	}
	c.save(l, "key", at("delete", "0", "x", nil), at("update", "3", "z", M{"value": "Z"}), insert(M{"value": "end"}))
	eq(t, "list deletes by position", c.rows(l, "key").col("value"), "y,x,Z,end")
	c.reject("has changed", l, "key", at("delete", "0", "not y", nil))

	c.save("pgpeek_test:set", "key", update("member", "one", M{"member": "uno"}))
	eq(t, "set", c.rows("pgpeek_test:set", "key").col("member"), "two,uno")
	c.save("pgpeek_test:z", "key", update("member", "low", M{"score": "30"}))
	eq(t, "zset is by score", c.rows("pgpeek_test:z", "key").col("member"), "high,low")
	c.save("pgpeek_test:st", "key", insert(M{"fields": `{"n": 5}`}))
	eq(t, "stream", strings.HasPrefix(c.rows("pgpeek_test:st", "key").col("fields"), `{"name":"Ann"},{"n":"5"}`), true)
	eq(t, "structure", c.structure(h, "key").PK, []string{"field"})
	eq(t, "export key", c.export(h, "key", "csv"), "field,value\na,10\nc,3\n")

	eq(t, "array reply", c.run("LRANGE pgpeek_test:l 0 1").Rows, [][]any{{"1", "y"}, {"2", "x"}})
	eq(t, "nil reply", c.run("GET pgpeek_test:none").Rows, [][]any{{nil}})
	c.refuse("MONITOR", "not available")
	var info Info
	c.get(&info, "info", nil, nil)
	eq(t, "every key is counted", []any{c.run("DBSIZE").Rows[0][0], c.rows("*", "table").Total}, []any{fmt.Sprint(info.Tables), info.Tables})
	if strings.Contains(info.Product, "Cluster") {
		c.refuse("FLUSHALL", "single node")
		c.refuse("MULTI", "single node")
	}
	c.refuse(`GET "open`, "not closed")

	ro := connect(t, dsn, false)
	for _, cmd := range []string{"DEL pgpeek_test:s", "FLUSHALL", "EVAL \"return redis.call('del','pgpeek_test:s')\" 0", "CONFIG SET maxmemory 0",
		"GET pgpeek_test:s\nSET pgpeek_test:s 1", "SORT pgpeek_test:l ALPHA STORE pgpeek_test:s"} {
		ro.refuse(cmd, "read-only mode")
	}
	eq(t, "reads pass", ro.run("GET pgpeek_test:s").Rows, [][]any{{"hello world"}})
	eq(t, "subcommands pass", ro.run("OBJECT ENCODING pgpeek_test:s").Rows, [][]any{{"embstr"}})
}

// ---------- MongoDB ----------

func TestMongoDB(t *testing.T)           { testMongo(t, server(t, "MONGODB"), false) }
func TestMongoDBReplicaSet(t *testing.T) { testMongo(t, server(t, "MONGODB_RS"), true) }

func testMongo(t *testing.T, dsn string, atomic bool) {
	c := connect(t, dsn, true)
	c.db, c.schema = "pgpeek_test", "pgpeek_test"
	c.run(`{dropDatabase: 1}`)
	c.run(`db.people.insertMany([
	  {_id: ObjectId("65a000000000000000000001"), name: 'Ann', age: 30, big: NumberLong(5), score: 1.0, at: ISODate("2024-02-29T10:00:00Z"), tags: ["a", "b"], deep: {n: NumberLong(1), x: 2.0}},
	  {_id: 2, name: "Bob", age: 40, extra: true}, // mixed _id types
	  {_id: "three", name: "Cid", age: null, "odd.name": 1},
	])`)
	first := "65a000000000000000000001"
	g := c.rows("people", "table", "sort", "name")
	eq(t, "names", g.col("name"), "Ann,Bob,Cid")
	eq(t, "ids", g.col("_id"), first+",2,three")
	eq(t, "first column", g.Columns[0].Name, "_id")
	eq(t, "date", g.col("at"), "2024-02-29T10:00:00.000Z,NULL,NULL")
	eq(t, "array", strings.Split(g.col("tags"), ",NULL")[0], `["a","b"]`)
	eq(t, "total", []any{g.Total, g.Exact}, []any{3, true})
	eq(t, "tree", names(c.tree("pgpeek_test").Tables), []string{"people"})

	for f, want := range map[string]string{
		filters("age", "=", "40"): "Bob", filters("age", ">", "9"): "Ann,Bob", filters("age", "!=", "30"): "Bob,Cid",
		filters("name", "like", "%b"): "Bob", filters("name", "ilike", "a__"): "Ann", filters("at", ">", "2024-01-01"): "Ann",
		filters("_id", "=", first): "Ann", filters("extra", "=", "true"): "Bob", filters("age", "is null", ""): "Cid",
	} {
		eq(t, f, c.rows("people", "table", "sort", "name", "filters", f).col("name"), want)
	}
	eq(t, "search", c.rows("people", "table", "search", "CI").col("name"), "Cid")
	eq(t, "search a number", c.rows("people", "table", "search", "40").col("name"), "Bob")

	c.save("people", "table",
		update("_id", first, M{"age": "31", "big": "6", "score": "2", "deep": `{"n": 7, "x": 3}`, "at": "2025-01-01"}),
		update("_id", "2", M{"name": "123"}), remove("_id", "three"), insert(M{"name": "Dee", "age": "5"}))
	r := c.run(`db.people.aggregate([{$match: {name: "Ann"}}, {$project: {_id: 0, types: [{$type: "$age"}, {$type: "$big"}, {$type: "$score"}, {$type: "$deep.n"}, {$type: "$deep.x"}, {$type: "$at"}]}}])`)
	eq(t, "types survive edits", r.Rows[0][0], `["int","long","double","long","double","date"]`)
	eq(t, "text stays text", c.run(`db.people.countDocuments({name: "123"})`).Rows[0][0], "1")
	eq(t, "inserted type", c.run(`db.people.find({age: {$type: "int"}, name: "Dee"}).count()`).Rows[0][0], "1")
	c.reject("not a valid int", "people", "table", update("_id", "2", M{"age": "old"}))
	c.reject("cannot be changed", "people", "table", update("_id", "2", M{"_id": "3"}))
	c.reject("no longer exists", "people", "table", remove("_id", "three"))
	c.run(`db.people.insertOne({_id: "2", name: "twin"})`)
	c.reject("two documents", "people", "table", remove("_id", "2"))
	c.run(`db.people.deleteOne({_id: "2"})`)

	// Whole documents.
	var full Result
	c.get(&full, "row", c.params("people", "table", "key", `{"_id":"`+first+`"}`), nil)
	doc := strings.Replace(full.Doc, `"Ann"`, `"Anna"`, 1)
	c.save("people", "table", M{"action": "replace", "key": M{"_id": first}, "doc": doc})
	eq(t, "replaced", c.run(`db.people.find({name: "Anna", big: {$type: "long"}, "deep.x": {$type: "double"}}).count()`).Rows[0][0], "1")
	c.save("people", "table", M{"action": "insert", "doc": `{_id: 9, name: 'Eve', nested: {a: [1, 2]}}`})

	// A batch that fails half way: the second insert repeats an _id.
	msg, body := c.change("people", "table", M{"action": "insert", "doc": `{_id: 50}`}, M{"action": "insert", "doc": `{_id: 9}`})
	left := c.run(`db.people.countDocuments({_id: 50})`).Rows[0][0]
	eq(t, "all or nothing", []any{strings.Contains(msg, "nothing was saved"), left, body["applied"]}, []any{true, "0", nil})
	// Every kind of edit is taken back, whether by a transaction or by pgpeek.
	before := c.export("people", "table", "json")
	c.reject("nothing was saved", "people", "table", remove("_id", "2"), update("_id", first, M{"age": "77", "added": "x", "another": "y"}),
		M{"action": "replace", "key": M{"_id": "9"}, "doc": `{other: 1}`}, M{"action": "insert", "doc": `{b: 1, _id: 51}`}, insert(M{"name": "No"}), M{"action": "insert", "doc": `{_id: 51}`})
	sorted := func(s string) []string { l := strings.Split(strings.Trim(s, "[]\n"), ",\n"); slices.Sort(l); return l }
	eq(t, "undone", sorted(c.export("people", "table", "json")), sorted(before))

	rec, _ := csv.NewReader(strings.NewReader(c.export("people", "table", "csv"))).ReadAll()
	eq(t, "csv has every field", strings.Contains(strings.Join(rec[0], ","), "nested"), true)
	var objects []M
	eq(t, "json", json.Unmarshal([]byte(c.export("people", "table", "json")), &objects), nil)
	eq(t, "json rows", len(objects), 4)

	c.run(`db.people.createIndex({name: 1, age: -1}, {unique: true})`)
	s := c.structure("people", "table")
	eq(t, "indexes", []any{len(s.Indexes), s.Indexes[1].Name}, []any{2, "name_1_age_-1"})
	c.run(`{create: "adults", viewOn: "people", pipeline: [{$match: {age: {$gt: 35}}}]}`)
	eq(t, "view", c.rows("adults", "view").col("name"), "123")
	c.refuse(`db.people.deleteMany()`, "needs 1 argument")
	c.refuse(`db.people.updateOne({}, {name: 1})`, "operators")
	c.refuse(`db.people.find({name: Bob})`, "quotes")
	var plan Result
	c.get(&plan, "query", nil, M{"db": c.db, "sql": `db.people.find({age: 40})`, "explain": "Analyze"})
	eq(t, "plan", strings.Contains(plan.Rows[0][0].(string), "executionStats"), true)

	var sizes []Object
	c.get(&sizes, "sizes", url.Values{"db": {c.db}}, nil)
	eq(t, "sizes", []any{len(sizes), sizes[0].Name, *sizes[0].Rows, *sizes[0].Size > 0}, []any{1, "people", 4, true})

	// Paging, and a total that takes too long to count.
	c.run(`db.many.insertMany([` + strings.Repeat(`{a: 1},`, 100) + `])`)
	g = c.rows("many", "table", "limit", "30", "offset", "90")
	eq(t, "last page", []any{len(g.Rows), g.Total, g.More}, []any{10, 100, false})
	g = c.rows("many", "table", "limit", "50", "offset", "50")
	eq(t, "full last page", []any{len(g.Rows), g.Total, g.More}, []any{50, 100, false})
	g = c.rows("many", "table", "limit", "50", "filters", filters("a", "=", "1"))
	eq(t, "filtered page", []any{len(g.Rows), g.Total, g.More}, []any{50, 100, true})
	c.run(`db.more.insertMany([` + strings.Repeat(`{a: 1},`, 600) + `])`)
	c.run(`{create: "slow", viewOn: "more", pipeline: [{$match: {$expr: {$function: {body: "function() { sleep(10); return true }", args: [], lang: "js"}}}}]}`)
	start := time.Now()
	g = c.rows("slow", "view", "limit", "2")
	eq(t, "slow count", []any{len(g.Rows), g.Total, g.More, time.Since(start) < 4*time.Second}, []any{2, nil, true, true})

	ro := connect(t, dsn, false)
	ro.db = c.db
	for _, q := range []string{`db.people.deleteMany({})`, `db.people.drop()`, `{dropDatabase: 1}`, `db.people.aggregate([{$out: "copy"}])`,
		`db.people.aggregate([{$match: {}}, {$merge: {into: "copy"}}])`, `db.adminCommand({shutdown: 1})`} {
		ro.refuse(q, "read-only mode")
	}
	eq(t, "reads pass", len(ro.run(`db.people.find().sort({name: 1}).limit(2)`).Rows), 2)
}

// The server's names for types must match the ones pgpeek gives to values.
func TestMongoShape(t *testing.T) {
	ctx := t.Context()
	m, err := openMongo(ctx, server(t, "MONGODB"))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	at := Target{DB: "pgpeek_shape_test", Table: "all", Kind: "table"}
	defer m.c.Database(at.DB).Drop(ctx)
	m.c.Database(at.DB).Drop(ctx)
	bin := func(subtype byte, n int) bson.Binary { return bson.Binary{Subtype: subtype, Data: make([]byte, n)} }
	docs := []bson.D{
		{{Key: "_id", Value: 1}, {Key: "s", Value: "x"}, {Key: "l", Value: int64(1)}, {Key: "f", Value: 1.5}, {Key: "b", Value: true}, {Key: "n", Value: nil}},
		{{Key: "_id", Value: bson.NewObjectID()}, {Key: "new", Value: bson.D{{Key: "x", Value: 1}}}, {Key: "s", Value: bson.A{1}}, {Key: "d", Value: bson.DateTime(5)}},
		{{Key: "_id", Value: "z"}, {Key: "u", Value: bin(4, 16)}, {Key: "u3", Value: bin(3, 16)}, {Key: "u5", Value: bin(5, 16)}, {Key: "bin", Value: bin(0, 40)}, {Key: "short", Value: bin(4, 3)}},
		{{Key: "_id", Value: 4}, {Key: "dec", Value: bson.NewDecimal128(0, 1)}, {Key: "re", Value: bson.Regex{Pattern: "a"}}, {Key: "ts", Value: bson.Timestamp{T: 1}}, {Key: "min", Value: bson.MinKey{}}, {Key: "js", Value: bson.JavaScript("1")}},
		{{Key: "_id", Value: 5}, {Key: "u", Value: bson.Binary{Subtype: 4, Data: bytes.Repeat([]byte{0xff}, 16)}}, {Key: "a.b", Value: 1}, {Key: "$c", Value: 1}, {Key: "", Value: 1}},
	}
	if _, err := m.coll(at).InsertMany(ctx, docs); err != nil {
		t.Fatal(err)
	}
	show := func(fields []mongoField) (out []string) {
		for _, f := range fields {
			out = append(out, fmt.Sprintf("%s %v %d", f.name, f.types, f.seen))
		}
		return out
	}
	got, n, err := m.sample(ctx, at)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "sampled", n, len(docs))
	eq(t, "fields", show(got), show(fieldsOf(nil, docs)))
}

func TestUndoFails(t *testing.T) {
	ok := func(context.Context) error { return nil }
	stuck := func(context.Context) error { return errors.New("stuck") }
	write := func(undo func(context.Context) error, err error) mongoWrite {
		return func(context.Context) (func(context.Context) error, error) { return undo, err }
	}
	err := runWrites(context.Background(), []mongoWrite{write(ok, nil), write(stuck, nil), write(ok, nil), write(nil, errors.New("boom"))})
	var partial *partialError
	if !errors.As(err, &partial) {
		t.Fatal(err)
	}
	eq(t, "still saved", partial.applied, []int{0, 1})
}

func TestShellValues(t *testing.T) {
	for in, want := range map[string]string{
		`{a: 1, 'b c': "x\u00e9\n", $gt: [1, 2,], n: null,}`: `{"a":1,"b c":"xé\n","$gt":[1,2],"n":null}`,
		`{"$oid": "65a000000000000000000001"}`:               `{"$oid":"65a000000000000000000001"}`,
		`{"$date": "2024-01-01T00:00:00Z"}`:                  `{"$date":"2024-01-01T00:00:00Z"}`,
		`/a[/]b/i`:                                           `{"$regularExpression":{"pattern":"a[/]b","options":"i"}}`,
		`"\ud83d\ude00"`:                                     `"😀"`,
		`-1.5e3`:                                             `-1500.0`,
	} {
		v, err := parseValue(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
		} else if got := extJSON(v); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
	for _, bad := range []string{``, `{a 1}`, `{a: 1} x`, `"open`, `[1`, `{a: foo}`, `"\u12"`, `"\ud83d\u12"`, `/x`, `ObjectId("x")`, `new`} {
		if v, err := parseValue(bad); err == nil {
			t.Errorf("%s should fail, got %v", bad, v)
		}
	}
}

// ---------- Cassandra ----------

func TestCassandra(t *testing.T) { testCassandra(t, server(t, "CASSANDRA")) }
func TestScylla(t *testing.T)    { testCassandra(t, server(t, "SCYLLA")) }

func testCassandra(t *testing.T, dsn string) {
	c := connect(t, dsn, true)
	eq(t, "has a name", c.db != "", true)
	c.schema = "pgpeek_test"
	c.run("drop keyspace if exists pgpeek_test")
	c.run("create keyspace pgpeek_test with replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': 1}")
	c.run("create type pgpeek_test.addr (street text, no int)")
	c.run(`create table pgpeek_test.items (p int, c text, name text, "Mixed" int, u uuid, at timestamp, tags set<text>, m map<text, int>,
	  a frozen<addr>, tu tuple<int, text>, b blob, ok boolean, d decimal, big varint, day date, primary key (p, c))`)
	id := "11111111-2222-3333-4444-555555555555"
	values := M{"p": "1", "c": "it's", "name": `say "hi"`, "Mixed": "0", "u": id, "at": "2024-02-29 10:00:00.123Z", "tags": `["a","b"]`,
		"m": `{"x":1}`, "a": `{"street":"Main","no":5}`, "tu": `[1,"x"]`, "b": "0xff00", "ok": "false", "d": "1.25", "big": "123456789012345678901234567890", "day": "2024-02-29"}
	c.save("items", "table", insert(values), insert(M{"p": "1", "c": "zz"}))
	g := c.rows("items", "table")
	for name, want := range values {
		got := strings.TrimSuffix(strings.TrimSuffix(g.col(name), ",NULL"), ",zz")
		if name == "p" {
			got = strings.TrimSuffix(got, ",1")
		}
		tight := strings.NewReplacer(": ", ":", ", ", ",")
		eq(t, name, tight.Replace(got), tight.Replace(want.(string)))
	}
	k := func(p, ck string) M { return M{"p": p, "c": ck} }
	c.save("items", "table", M{"action": "update", "key": k("1", "it's"), "values": M{"name": nil, "tags": `["c"]`, "Mixed": "7"}})
	g = c.rows("items", "table", "filters", filters("Mixed", "=", "7"))
	eq(t, "after update", g.col("name")+g.col("tags"), `NULL["c"]`)
	c.reject("already exists", "items", "table", M{"action": "delete", "key": k("1", "it's")}, insert(M{"p": "1", "c": "zz"}))
	c.reject("no longer exists", "items", "table", M{"action": "update", "key": k("9", "x"), "values": M{"name": "ghost"}})
	c.reject("primary key", "items", "table", M{"action": "update", "key": k("1", "zz"), "values": M{"c": "other"}})
	c.reject("as JSON", "items", "table", M{"action": "update", "key": k("1", "zz"), "values": M{"tags": "a, b"}})
	eq(t, "nothing was lost", len(c.rows("items", "table").Rows), 2)

	r := c.run(`select name, "Mixed", tu, tags, at, b, day, big, ok from pgpeek_test.items where p = 1 and c = 'it''s'`)
	eq(t, "editor", r.Rows, [][]any{{nil, "7", "(1, x)", `["c"]`, "2024-02-29 10:00:00.123Z", "0xff00", "2024-02-29", "123456789012345678901234567890", "false"}})

	// Paging without OFFSET, forwards and by jumping.
	c.run("create table pgpeek_test.many (id int primary key, v text)")
	var changes []M
	for i := range 120 {
		changes = append(changes, insert(M{"id": json.Number(string(rune('0'+i/100))).String() + string(rune('0'+i/10%10)) + string(rune('0'+i%10)), "v": "x"}))
	}
	c.save("many", "table", changes[:60]...)
	c.save("many", "table", changes[60:]...)
	seen := map[string]bool{}
	for _, offset := range []string{"0", "50", "100"} {
		g = c.rows("many", "table", "limit", "50", "offset", offset)
		for _, id := range strings.Split(g.col("id"), ",") {
			seen[id] = true
		}
	}
	eq(t, "every row once", len(seen), 120)
	eq(t, "last page", []any{g.Total, g.More}, []any{120, false})
	eq(t, "jump", len(c.rows("many", "table", "limit", "25", "offset", "75").Rows), 25)
	eq(t, "csv", strings.Count(c.export("many", "table", "csv"), "\n"), 121)
	var objects []M
	eq(t, "json", json.Unmarshal([]byte(c.export("items", "table", "json")), &objects), nil)

	tree := c.tree("pgpeek_test")
	eq(t, "tree", []any{names(tree.Tables), names(tree.Types)}, []any{[]string{"items", "many"}, []string{"addr"}})
	eq(t, "pk", c.structure("items", "table").PK, []string{"p", "c"})
	var def string
	c.get(&def, "definition", c.params("items", "table"), nil)
	eq(t, "definition", strings.Contains(def, "CREATE TABLE pgpeek_test.items"), true)

	ro := connect(t, dsn, false)
	for _, q := range []string{"truncate pgpeek_test.items", "/* select */ delete from pgpeek_test.items where p = 1", "-- select\ndrop table pgpeek_test.items",
		"begin batch delete from pgpeek_test.items where p = 1; apply batch"} {
		ro.refuse(q, "read-only mode")
	}
	eq(t, "reads pass", len(ro.run("-- all\nselect * from pgpeek_test.items").Rows), 2)
}

// ---------- shared pieces ----------

func TestRedact(t *testing.T) {
	for in, want := range map[string]string{
		"postgresql://u:secret@h:5432/db?sslmode=require": "h/db",
		"mongodb://u:secret@a:1,b:2/db?replicaSet=x":      "a:1,b:2/db",
		"mongodb://u:se@cret@a:1,b:2/db":                  "connection string",
		"cassandra://u:se?cret@a,b/ks":                    "connection string",
		"redis://:secret@h:6379/0":                        "h/0",
		"host=h password=secret":                          "connection string",
		"sqlite:a.db":                                     "a.db",
	} {
		if got := redact(in); got != want {
			t.Errorf("redact(%s) = %q, want %q", in, got, want)
		}
	}
}

// No error may repeat any part of a password that was not encoded.
func TestUnclearURL(t *testing.T) {
	for _, scheme := range []string{"postgresql", "mysql", "redis", "rediss", "cassandra"} {
		for _, password := range []string{"12/secret", "12?secret", "12#secret", "p@secret", "p@secret/x", "p@secret?x", "p@secret#x", "1/secret@x"} {
			_, err := openEngine(t.Context(), scheme+"://me:"+password+"@127.0.0.1:1/0", false, time.Second)
			if err == nil || strings.Contains(err.Error(), "secret") {
				t.Errorf("%s with password %s: %v", scheme, password, err)
			}
		}
	}
	if _, err := openEngine(t.Context(), "host=127.0.0.1 port=1 password=a secret", false, time.Second); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("settings with an unquoted space: %v", err)
	}
	for _, rest := range []string{"me:p%40ss@h/db?sslmode=require", "h/db", "me@h", ":p@h:1/0", "me:p@h/db?tls-ca=/a/b.pem"} {
		if unclear(rest) {
			t.Errorf("%s should be accepted", rest)
		}
	}
}

// The website's demo runs a copy of the interface.
func TestDemoCopies(t *testing.T) {
	for _, name := range []string{"app.js", "map.js", "style.css"} {
		a, _ := os.ReadFile(filepath.Join("web", name))
		b, err := os.ReadFile(filepath.Join("docs", "demo", name))
		if err != nil || !bytes.Equal(a, b) {
			t.Errorf("docs/demo/%s differs from web/%s (%v). Run: cp web/%s docs/demo/", name, name, err, name)
		}
	}
}

func TestUnsupported(t *testing.T) {
	for _, in := range []string{"oracle://h/db", "nonsense", "mysql//typo"} {
		if _, err := openEngine(context.Background(), in, true, time.Second); err == nil || !strings.Contains(err.Error(), "Supported") {
			t.Errorf("%s: %v", in, err)
		}
	}
}
