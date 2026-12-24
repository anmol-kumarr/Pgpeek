package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	cellLimit = 300     // bytes of one value sent to the grid
	countCap  = 100_000 // filtered counts stop here
	sqlCap    = 1_000   // rows shown by the editor
)

// Engine is one kind of database. The API and the UI only know this interface;
// everything specific to a database lives behind it.
type Engine interface {
	Traits() Traits
	Info(ctx context.Context) (*Info, error)
	// Tree lists every schema and object of one database.
	Tree(ctx context.Context, db string) (any, error)
	Structure(ctx context.Context, t Target) (any, error)
	Diagram(ctx context.Context, db, schema string) (any, error)
	Definition(ctx context.Context, t Target, oid string) (any, error)
	Rows(ctx context.Context, t Target, q RowQuery) (*Page, error)
	// Row returns one row with untruncated values.
	Row(ctx context.Context, t Target, key map[string]*string) (*Result, error)
	// Change applies every edit or none. An engine that cannot promise that
	// returns a partialError saying which edits were saved.
	Change(ctx context.Context, t Target, changes []rowChange) error
	Query(ctx context.Context, db, text string, mode queryMode) (*Result, error)
	Export(ctx context.Context, t Target, q RowQuery, out *download) error
	Close()
}

// Traits tells the UI what a database can do and what its parts are called.
type Traits struct {
	ID            string              `json:"id"`
	Lang          string              `json:"lang"`   // label of the editor tab
	Groups        []Group             `json:"groups"` // object lists in the sidebar
	Tabs          map[string][]string `json:"tabs"`   // by object kind; "" is a schema
	Editable      []string            `json:"editable"`
	Ops           []string            `json:"ops"`
	Search        bool                `json:"search"`
	Sort          bool                `json:"sort"`
	Booleans      bool                `json:"booleans"`  // "boolean" columns hold true/false
	Documents     bool                `json:"documents"` // rows can be edited as JSON
	Explain       []string            `json:"explain"`
	Template      string              `json:"template"` // query for one object
	Quote         string              `json:"quote"`    // identifier quote used in Template
	Starter       string              `json:"starter"`  // first text in the editor
	Hint          string              `json:"hint"`     // short help under the editor
	DefaultSchema string              `json:"defaultSchema"`

	Sizes bool `json:"sizes"` // the engine is a sizer: sizes come after the tree
	// serverTimeout: the server stops slow statements itself, so its own error
	// message should arrive before ours.
	serverTimeout bool
}

type Group struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Kind  string `json:"kind"`
}

type Info struct {
	Product   string   `json:"product"`
	Version   string   `json:"version"`
	User      string   `json:"user"`
	Host      string   `json:"host"`
	Current   string   `json:"current"`
	Databases []string `json:"databases"`
	Tables    int      `json:"tables"`
	Counted   string   `json:"-"` // what Tables counts, for the terminal
}

// Target names one table-like object.
type Target struct{ DB, Schema, Table, Kind string }

type RowQuery struct {
	Filters []filter
	Search  string
	Sort    string
	Desc    bool
	Limit   int
	Offset  int
}

type filter struct {
	Column string `json:"column"`
	Op     string `json:"op"`
	Value  string `json:"value"`
}

type rowChange struct {
	Action string
	Key    map[string]*string
	Values map[string]*string // nil = NULL; absent = default
	Doc    string             // whole document as JSON (Traits.Documents)
}

// queryMode says how editor text may run. Explain is "" or a Traits.Explain label.
type queryMode struct {
	Write   bool
	Explain string
}

type Column struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type Result struct {
	Columns   []Column `json:"columns"`
	Rows      [][]any  `json:"rows"` // nil, a string, or a clipped cell
	Command   string   `json:"command"`
	Truncated bool     `json:"truncated"` // row cap reached
	Doc       string   `json:"doc,omitempty"`
	MS        int64    `json:"ms"`
}

type Page struct {
	Columns []Column          `json:"columns"`
	Rows    [][]any           `json:"rows"`
	PK      []string          `json:"pk"`
	Total   *int64            `json:"total"`  // nil when the database cannot tell cheaply
	Exact   bool              `json:"exact"`  // otherwise an estimate
	Capped  bool              `json:"capped"` // counting stopped at countCap
	More    bool              `json:"more"`
	Links   map[string]string `json:"links,omitempty"` // column: kind of object it opens
	Note    string            `json:"note,omitempty"`
	Offset  int               `json:"offset"`
	Limit   int               `json:"limit"`
	MS      int64             `json:"ms"`
}

// count records a total and works out whether another page follows.
func (p *Page) count(total int64, exact bool) {
	p.Total, p.Exact = &total, exact
	p.More = len(p.Rows) == p.Limit
	if exact {
		p.More = int64(p.Offset+len(p.Rows)) < total
	}
}

// sizer is an Engine that lists objects much faster than their sizes.
type sizer interface {
	Sizes(ctx context.Context, db string) ([]Object, error)
}

// together runs functions at the same time and returns the first error, which
// also cancels the others.
func together(ctx context.Context, fns ...func(context.Context) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Go(func() {
			if err := fn(ctx); err != nil {
				cancel(err)
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

// Sidebar objects, for engines that build the tree in Go.
type Schema struct {
	Name      string   `json:"name"`
	Tables    []Object `json:"tables"`
	Views     []Object `json:"views,omitempty"`
	MatViews  []Object `json:"matviews,omitempty"`
	Functions []Object `json:"functions,omitempty"`
	Types     []Object `json:"types,omitempty"`
	Triggers  []Object `json:"triggers,omitempty"`
}

type Object struct {
	Name string  `json:"name"`
	OID  string  `json:"oid,omitempty"`
	Args *string `json:"args,omitempty"`
	Rows *int64  `json:"rows,omitempty"`
	Size *int64  `json:"size,omitempty"`
}

type Structure struct {
	Columns      []Field      `json:"columns"`
	PK           []string     `json:"pk"`
	Indexes      []Index      `json:"indexes"`
	Constraints  []Constraint `json:"constraints"`
	FKs          []ForeignKey `json:"fks"`
	ReferencedBy []Reference  `json:"referencedBy"`
	Privileges   []any        `json:"privileges"`
	Stats        [][2]any     `json:"stats"` // names ending in "Bytes" are sizes
}

type Field struct {
	Name      string   `json:"name"`
	Type      string   `json:"type"`
	NotNull   bool     `json:"notnull"`
	Default   *string  `json:"default"`
	Identity  bool     `json:"identity"`
	Generated bool     `json:"generated"` // never editable
	Locked    bool     `json:"locked"`    // set once, when the row is added
	Enum      []string `json:"enum"`
	Comment   string   `json:"comment"`
}

type Index struct {
	Name string `json:"name"`
	Def  string `json:"def"`
	Size *int64 `json:"size"`
}

type Constraint struct {
	Name string `json:"name"`
	Def  string `json:"def"`
}

type ForeignKey struct {
	Name       string   `json:"-"`
	Columns    []string `json:"columns"`
	DB         string   `json:"db,omitempty"`
	Schema     string   `json:"schema"`
	Table      string   `json:"table"`
	RefColumns []string `json:"refColumns"`
}

func (f ForeignKey) def() string {
	return fmt.Sprintf("FOREIGN KEY (%s) REFERENCES %s (%s)",
		strings.Join(f.Columns, ", "), f.Table, strings.Join(f.RefColumns, ", "))
}

type Reference struct {
	Name string `json:"name"`
	From string `json:"from"`
	Def  string `json:"def"`
}

// newStructure has no nil lists, which the UI would receive as null.
func newStructure() *Structure {
	return &Structure{
		Columns: []Field{}, PK: []string{}, Indexes: []Index{}, Constraints: []Constraint{},
		FKs: []ForeignKey{}, ReferencedBy: []Reference{}, Privileges: []any{}, Stats: [][2]any{},
	}
}

type Diagram struct {
	Tables []DiagramTable `json:"tables"`
	Links  []DiagramLink  `json:"links"`
}

type DiagramTable struct {
	Name    string          `json:"name"`
	Columns []DiagramColumn `json:"columns"`
}

type DiagramColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
	PK   bool   `json:"pk"`
	FK   bool   `json:"fk"`
}

type DiagramLink struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Column string `json:"column"`
}

// partialError reports a batch that stopped after some edits were saved.
type partialError struct {
	applied []int // positions in the batch
	err     error
}

func (e *partialError) Error() string {
	return fmt.Sprintf("%v\n%d other change(s) in this batch were already saved and could not be undone.", e.err, len(e.applied))
}
func (e *partialError) Unwrap() error { return e.err }

var errNoKey = errors.New("this table has no primary key, so a single row cannot be identified")

// clip shortens long values; a clipped cell is sent as {"v": prefix, "n": size}.
func clip(b []byte, limit int) any {
	if b == nil {
		return nil
	}
	if limit <= 0 || len(b) <= limit {
		return string(b)
	}
	return clipped(b, limit, int64(len(b)))
}

func clipped(b []byte, limit int, size int64) any {
	end := min(limit, len(b))
	for end > 0 && end < len(b) && b[end]&0xC0 == 0x80 { // do not split a UTF-8 rune
		end--
	}
	return map[string]any{"v": string(b[:end]), "n": size}
}

// trust returns a TLS configuration that accepts certificates issued by the CA
// in a PEM file, or by the system's CAs when no file is given.
func trust(caFile string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile == "" {
		return cfg, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	cfg.RootCAs = x509.NewCertPool()
	if !cfg.RootCAs.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s holds no PEM certificate", caFile)
	}
	return cfg, nil
}

func ptr[T any](v T) *T { return &v }

// ---------- choosing an engine ----------

const supported = "postgresql://  mysql://  mariadb://  sqlite:file.db  redis://  mongodb://  cassandra://"

func openEngine(ctx context.Context, url string, write bool, timeout time.Duration) (Engine, error) {
	if path, ok := sqlitePath(url); ok {
		return openSQLite(ctx, path, write)
	}
	scheme, rest, found := strings.Cut(url, "://")
	if !found {
		if strings.Contains(url, "=") { // libpq style: host=... dbname=...
			return openPostgres(ctx, url, timeout)
		}
		return nil, fmt.Errorf("not a database URL or an existing SQLite file. Supported:\n    %s", supported)
	}
	// Azure's MongoDB URLs have an @ in a setting, and the driver refuses unclear ones itself.
	if !strings.HasPrefix(strings.ToLower(scheme), "mongodb") && unclear(rest) {
		return nil, errors.New("the URL could not be read; write special characters in the password as codes: %40 for @, %2F for /, %3F for ?, %23 for #")
	}
	switch strings.ToLower(scheme) {
	case "postgres", "postgresql":
		return openPostgres(ctx, url, timeout)
	case "mysql", "mariadb":
		return openMySQL(ctx, url, timeout)
	case "redis", "rediss", "valkey", "valkeys":
		return openRedis(ctx, url, timeout)
	case "mongodb", "mongodb+srv":
		return openMongo(ctx, url)
	case "cassandra", "scylla":
		return openCassandra(ctx, url, timeout)
	}
	return nil, fmt.Errorf("%s:// is not supported. Supported:\n    %s", scheme, supported)
}

// unclear reports whether a special character in the password could make part
// of it pass for the host or database, and so end up in an error message.
func unclear(rest string) bool {
	at := strings.LastIndex(rest, "@")
	return at >= 0 && strings.ContainsAny(rest[:at], "@/?#")
}

// sqlitePath recognises sqlite:path, file:path and plain paths to a file.
func sqlitePath(url string) (string, bool) {
	path, explicit := url, false
	for _, prefix := range []string{"sqlite3:", "sqlite:", "file:"} {
		if rest, ok := strings.CutPrefix(url, prefix); ok {
			path, explicit = strings.TrimPrefix(rest, "//"), true
			break
		}
	}
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, rest)
		}
	}
	if explicit {
		return path, true
	}
	if strings.Contains(url, "://") {
		return "", false
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".db", ".db3", ".sqlite", ".sqlite3":
		return path, !strings.Contains(url, "=")
	}
	st, err := os.Stat(path)
	return path, err == nil && st.Mode().IsRegular()
}

// A URL with several hosts, which net/url rejects.
var multiHost = regexp.MustCompile(`^([A-Za-z0-9+]+://)([^@/?#]*@)?([A-Za-z0-9.,:_\-\[\]]+)(/[A-Za-z0-9_\-.]*)?(\?.*)?$`)
