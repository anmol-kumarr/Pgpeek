package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/connstring"
)

func TestBuildURL(t *testing.T) {
	kind := map[string]database{}
	for _, d := range databases {
		kind[d.label] = d
	}
	const password = `p@s:s/w?o#r%d+ &='"é`

	pg, err := pgx.ParseConfig(buildURL(kind["PostgreSQL"], "db.example.com", "5433", "me", password, "shop", true))
	if err != nil || pg.Host != "db.example.com" || pg.Port != 5433 || pg.User != "me" || pg.Password != password || pg.Database != "shop" || pg.TLSConfig == nil {
		t.Errorf("PostgreSQL: %+v %v", pg, err)
	}
	my, err := mysqlConfig(buildURL(kind["MySQL"], "::1", "3306", "me", password, "", false))
	if err != nil || my.Addr != "[::1]:3306" || my.User != "me" || my.Passwd != password || my.DBName != "" {
		t.Errorf("MySQL: %+v %v", my, err)
	}
	re, err := redis.ParseURL(buildURL(kind["Redis"], "cache.example.com", "6379", "", password, "2", true))
	if err != nil || re.Addr != "cache.example.com:6379" || re.Username != "" || re.Password != password || re.DB != 2 || re.TLSConfig == nil {
		t.Errorf("Redis: %+v %v", re, err)
	}
	mo, err := connstring.Parse(buildURL(kind["MongoDB"], "localhost", "27017", "me", password, "shop", false))
	if err != nil || mo.Username != "me" || mo.Password != password || mo.Database != "shop" || mo.AuthSource != "admin" {
		t.Errorf("MongoDB: %+v %v", mo, err)
	}
	for _, c := range []struct{ got, want string }{
		{buildURL(kind["MongoDB"], "c0.ab1.mongodb.net", "", "me", "pw", "shop", false), "mongodb+srv://me:pw@c0.ab1.mongodb.net/shop"},
		{buildURL(kind["Cassandra"], "a.example.com", "9042", "me", "p@/w", "ks", true), "cassandra://me:p%40%2Fw@a.example.com:9042/ks?tls=true"},
		{buildURL(kind["Redis"], "localhost", "6379", "", "", "0", false), "redis://localhost:6379/0"},
		{cleanURL(` psql 'postgresql://u:p@h/db' `, "postgresql"), "postgresql://u:p@h/db"},
		{cleanURL("u:p@h/db", "mysql"), "mysql://u:p@h/db"},
		{cleanURL("host=h dbname=d", "postgresql"), "host=h dbname=d"},
	} {
		if c.got != c.want {
			t.Errorf("got %s, want %s", c.got, c.want)
		}
	}
}

func TestCleanPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "my data.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	for _, in := range []string{path, "'" + path + "' ", dir + `/my\ data.db `} {
		if got := cleanPath(in); got != path {
			t.Errorf("%s: got %s", in, got)
		}
	}
}

func TestKeyboard(t *testing.T) {
	k := keyboard{pending: []byte("\x1b[B\x1b[1;5A\r\nredis://h\r\nnext")}
	for _, want := range []string{"down", "up", "enter", "paste"} {
		if got, err := k.key(); got != want || err != nil {
			t.Fatalf("got %q %v, want %q", got, err, want)
		}
	}
	buf := make([]byte, 64)
	if n, _ := k.Read(buf); string(buf[:n]) != "redis://h\r" || string(k.pending) != "next" {
		t.Errorf("read %q, left %q", buf[:n], k.pending)
	}
}
