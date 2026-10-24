package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"strings"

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
