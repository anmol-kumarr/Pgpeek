package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// configHome keeps the tests away from the real saved connections.
func configHome(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(name, dir)
	}
}

func TestSaved(t *testing.T) {
	configHome(t)
	if list, err := loadSaved(); err != nil || len(list) != 0 {
		t.Fatalf("before saving: %v %v", list, err)
	}
	for _, s := range []saved{
		{"shop", "postgresql://u:secret@h/old", false},
		{"cache", "redis://:secret@h:6379/0", true},
		{"shop", "postgresql://u:secret@h/new", false},
		{"file", "some.db", false},
	} {
		if err := putSaved(s); err != nil {
			t.Fatal(err)
		}
	}
	list, err := loadSaved()
	if err != nil || len(list) != 3 || list[0].Name != "cache" || !list[0].ReadOnly {
		t.Fatalf("got %v %v", list, err)
	}
	if s, _ := findSaved(list, "shop"); s.URL != "postgresql://u:secret@h/new" {
		t.Errorf("not replaced: %s", s.URL)
	}
	if s, _ := findSaved(list, "file"); !filepath.IsAbs(strings.TrimPrefix(s.URL, "sqlite:")) {
		t.Errorf("a file must keep its full path: %s", s.URL)
	}
	for _, s := range list {
		if strings.Contains(s.describe(), "secret") {
			t.Errorf("password shown: %s", s.describe())
		}
	}
	path, _ := savedPath()
	if st, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("file mode: %v %v", st.Mode(), err)
	}
	if err := removeSaved("shop"); err != nil {
		t.Error(err)
	}
	if err := removeSaved("shop"); err == nil {
		t.Error("removed twice")
	}

	// A damaged file is reported, and never overwritten.
	os.WriteFile(path, []byte("[{"), 0o600)
	if err := putSaved(saved{Name: "x", URL: "redis://h"}); err == nil {
		t.Error("damaged file accepted")
	}
	if b, _ := os.ReadFile(path); string(b) != "[{" {
		t.Errorf("damaged file overwritten: %s", b)
	}
}

func TestCheckName(t *testing.T) {
	for name, good := range map[string]bool{
		"shop": true, "my-shop_2": true, "": false, "list": false, "--read-only": false,
		"a b": false, "shop.db": false, "redis://h": false, "a/b": false, strings.Repeat("a", 41): false,
	} {
		if err := checkName(name); (err == nil) != good {
			t.Errorf("%q: %v", name, err)
		}
	}
}

func TestWithLogin(t *testing.T) {
	const password = `n@w:/?#%'\ &é`
	for in, host := range map[string]string{
		"postgresql://u:old@h/db?sslmode=disable":               "h",
		"postgresql://h/db?user=u&password=old&sslmode=disable": "h",
		"postgresql://h/db": "h",
		"host=h dbname=db user=u password=old sslmode=disable": "h",
		"postgresql://u:old@h:5432,h2:5432/db?sslmode=disable": "h",
	} {
		cfg, err := pgx.ParseConfig(withLogin(in, "me", password))
		if err != nil || cfg.Host != host || cfg.User != "me" || cfg.Password != password || cfg.Database != "db" {
			t.Errorf("%s: %v %v", in, cfg, err)
		}
	}
	for _, c := range []struct{ got, want string }{
		{withLogin("redis://:old@h:6379/0", "", "p@w"), "redis://:p%40w@h:6379/0"},
		{withLogin("redis://h:6379/0", "", ""), "redis://h:6379/0"},
		{withLogin("postgresql://h/db?user=u", "", "pw"), "postgresql://:pw@h/db?user=u"},
		{withLogin("mongodb://a:1,b:2", "me", "pw"), "mongodb://me:pw@a:1,b:2/?authSource=admin"},
		{withLogin("mongodb://h/db?tls=true", "me", "pw"), "mongodb://me:pw@h/db?tls=true&authSource=admin"},
		{withLogin("mongodb://u:old@h/db?appName=@x@", "me", "pw"), "mongodb://me:pw@h/db?appName=@x@"},
		{loginUser("mysql://a%40b:pw@h/db"), "a@b"},
		{loginUser("redis://:pw@h/0"), ""},
	} {
		if c.got != c.want {
			t.Errorf("got %s, want %s", c.got, c.want)
		}
	}
}

func TestIsAuthError(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&mysql.MySQLError{Number: 1045}, true},
		{&mysql.MySQLError{Number: 1049}, false},
		{fmt.Errorf("hello: %w", mongo.CommandError{Code: 18}), true},
		{errors.New("connection() error occurred during connection handshake: auth error: (AtlasError) bad auth : Authentication failed."), true},
		{errors.New("gocql: unable to create session: unable to discover protocol version: Provided username me and/or password are incorrect"), true},
		{errors.New("ERR invalid password"), true},
		{errors.New("dial tcp 127.0.0.1:1: connect: connection refused"), false},
		{nil, false},
	} {
		if got := isAuthError(c.err); got != c.want {
			t.Errorf("%v: got %v", c.err, got)
		}
	}
}

// PostgreSQL's answers, sent by a stand-in server.
func TestPostgresRefusal(t *testing.T) {
	for _, c := range []struct {
		code, message string
		want          bool
	}{
		{"28P01", `password authentication failed for user "me"`, true},
		{"28000", `role "me" does not exist`, true},
		{"28000", `no pg_hba.conf entry for host "1.2.3.4"`, false},
		{"3D000", `database "db" does not exist`, false},
	} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				b := pgproto3.NewBackend(conn, conn)
				b.ReceiveStartupMessage()
				b.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: c.code, Message: c.message})
				b.Flush()
				conn.Close()
			}
		}()
		_, err = openEngine(t.Context(), "postgresql://me:secret@"+ln.Addr().String()+"/db?sslmode=disable", false, time.Second)
		ln.Close()
		if err == nil || isAuthError(err) != c.want || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v", c.message, err)
		}
	}
}
