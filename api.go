package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"strconv"
	"time"
)

type API struct {
	db      Engine
	info    *Info
	write   bool
	timeout time.Duration
}

func newAPI(db Engine, info *Info, write bool, timeout time.Duration, static fs.FS) http.Handler {
	a := &API{db: db, info: info, write: write, timeout: timeout}
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(static))
	mux.HandleFunc("GET /api/info", a.json(a.getInfo))
	mux.HandleFunc("GET /api/tree", a.json(a.tree))
	mux.HandleFunc("GET /api/sizes", a.json(a.sizes))
	mux.HandleFunc("GET /api/rows", a.json(a.rows))
	mux.HandleFunc("GET /api/row", a.json(a.row))
	mux.HandleFunc("GET /api/structure", a.json(a.structure))
	mux.HandleFunc("GET /api/diagram", a.json(a.diagram))
	mux.HandleFunc("GET /api/definition", a.json(a.definition))
	mux.HandleFunc("GET /api/export", a.export)
	mux.HandleFunc("POST /api/query", a.json(a.query))
	mux.HandleFunc("POST /api/change", a.json(a.change))
	return mux
}

func (a *API) json(fn func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.timeout > 0 {
			limit := a.timeout
			if a.db.Traits().serverTimeout {
				limit += 5 * time.Second
			}
			ctx, cancel := context.WithTimeout(r.Context(), limit)
			defer cancel()
			r = r.WithContext(ctx)
		}
		out, err := fn(r)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			msg := pgMessage(err)
			if errors.Is(r.Context().Err(), context.DeadlineExceeded) {
				msg = fmt.Sprintf("Stopped after %s. Start pgpeek with a longer --timeout to allow more.", a.timeout)
			}
			body := map[string]any{"error": msg}
			var partial *partialError
			if errors.As(err, &partial) {
				body["applied"] = partial.applied
			}
			w.WriteHeader(http.StatusBadRequest)
			out = body
		}
		json.NewEncoder(w).Encode(out)
	}
}

func (a *API) target(r *http.Request) Target {
	q := r.URL.Query()
	t := Target{DB: q.Get("db"), Schema: q.Get("schema"), Table: q.Get("table"), Kind: q.Get("kind")}
	if t.DB == "" {
		t.DB = a.info.Current
	}
	return t
}

func rowQuery(r *http.Request) (RowQuery, error) {
	q := r.URL.Query()
	out := RowQuery{Search: q.Get("search"), Sort: q.Get("sort"), Desc: q.Get("dir") == "desc"}
	out.Limit, _ = strconv.Atoi(q.Get("limit"))
	if out.Limit <= 0 || out.Limit > 500 {
		out.Limit = 50
	}
	out.Offset, _ = strconv.Atoi(q.Get("offset"))
	out.Offset = max(out.Offset, 0)
	if f := q.Get("filters"); f != "" {
		return out, json.Unmarshal([]byte(f), &out.Filters)
	}
	return out, nil
}

func (a *API) getInfo(r *http.Request) (any, error) {
	info, err := a.db.Info(r.Context())
	if err != nil {
		return nil, err
	}
	return struct {
		*Info
		Write  bool   `json:"write"`
		Engine Traits `json:"engine"`
	}{info, a.write, a.db.Traits()}, nil
}

func (a *API) tree(r *http.Request) (any, error) {
	return a.db.Tree(r.Context(), a.target(r).DB)
}

func (a *API) sizes(r *http.Request) (any, error) {
	if db, ok := a.db.(sizer); ok {
		return db.Sizes(r.Context(), a.target(r).DB)
	}
	return []Object{}, nil
}

func (a *API) structure(r *http.Request) (any, error) {
	return a.db.Structure(r.Context(), a.target(r))
}

func (a *API) diagram(r *http.Request) (any, error) {
	t := a.target(r)
	return a.db.Diagram(r.Context(), t.DB, t.Schema)
}

func (a *API) definition(r *http.Request) (any, error) {
	return a.db.Definition(r.Context(), a.target(r), r.URL.Query().Get("oid"))
}

func (a *API) rows(r *http.Request) (any, error) {
	q, err := rowQuery(r)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	page, err := a.db.Rows(r.Context(), a.target(r), q)
	if err != nil {
		return nil, err
	}
	page.MS = time.Since(start).Milliseconds()
	return page, nil
}

func (a *API) row(r *http.Request) (any, error) {
	var key map[string]*string
	if err := json.Unmarshal([]byte(r.URL.Query().Get("key")), &key); err != nil {
		return nil, err
	}
	return a.db.Row(r.Context(), a.target(r), key)
}

func readBody(r *http.Request, v any) error {
	if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/json" {
		return errors.New("expected a JSON body")
	}
	return json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(v)
}

func (a *API) change(r *http.Request) (any, error) {
	if !a.write {
		return nil, errors.New("read-only mode: restart pgpeek without --read-only to change data")
	}
	var req struct {
		DB, Schema, Table, Kind string
		Changes                 []rowChange
	}
	if err := readBody(r, &req); err != nil {
		return nil, err
	}
	err := a.db.Change(r.Context(), Target{req.DB, req.Schema, req.Table, req.Kind}, req.Changes)
	return map[string]bool{"ok": err == nil}, err
}

func (a *API) query(r *http.Request) (any, error) {
	var req struct{ DB, SQL, Explain string }
	if err := readBody(r, &req); err != nil {
		return nil, err
	}
	// Explaining is always read-only, so analysing a write can never apply it.
	mode := queryMode{Write: a.write && req.Explain == "", Explain: req.Explain}
	start := time.Now()
	res, err := a.db.Query(r.Context(), req.DB, req.SQL, mode)
	if err != nil {
		return nil, err
	}
	res.MS = time.Since(start).Milliseconds()
	return res, nil
}

// export streams the whole (filtered) relation as CSV or JSON.
func (a *API) export(w http.ResponseWriter, r *http.Request) {
	t := a.target(r)
	out := &download{w: w, table: t.Table, asJSON: r.URL.Query().Get("format") == "json"}
	q, err := rowQuery(r)
	if err == nil {
		err = a.db.Export(r.Context(), t, q, out)
	}
	if err == nil {
		err = out.end()
	}
	if err != nil {
		if out.started {
			panic(http.ErrAbortHandler) // make the download fail visibly
		}
		http.Error(w, pgMessage(err), http.StatusBadRequest)
	}
}

// download writes rows as a CSV or JSON file.
type download struct {
	w       http.ResponseWriter
	table   string
	asJSON  bool
	started bool
	columns []string
	csv     *csv.Writer
	rows    int
}

// begin sends the headers. Errors before it still reach the user as text.
func (d *download) begin(columns []string) {
	ext, ct := "csv", "text/csv; charset=utf-8"
	if d.asJSON {
		ext, ct = "json", "application/json"
	}
	d.w.Header().Set("Content-Type", ct)
	d.w.Header().Set("Content-Disposition",
		mime.FormatMediaType("attachment", map[string]string{"filename": d.table + "." + ext}))
	d.started, d.columns = true, columns
	if d.asJSON {
		io.WriteString(d.w, "[")
	} else {
		d.csv = csv.NewWriter(d.w)
		d.csv.Write(columns)
	}
}

// row writes one row. Values are nil, a string, or JSON to include as it is.
func (d *download) row(values []any) error {
	if !d.asJSON {
		rec := make([]string, len(values))
		for i, v := range values {
			switch v := v.(type) {
			case string:
				rec[i] = v
			case json.RawMessage:
				rec[i] = string(v)
			}
		}
		return d.csv.Write(rec)
	}
	var b bytes.Buffer
	for i, v := range values {
		b.WriteByte("{,"[min(i, 1)])
		name, _ := json.Marshal(d.columns[i])
		value, err := json.Marshal(v)
		if err != nil {
			return err
		}
		b.Write(name)
		b.WriteByte(':')
		b.Write(value)
	}
	b.WriteByte('}')
	return d.raw(b.Bytes())
}

// raw writes one row that is already a JSON object.
func (d *download) raw(object []byte) error {
	if d.rows > 0 {
		io.WriteString(d.w, ",\n")
	}
	d.rows++
	_, err := d.w.Write(object)
	return err
}

func (d *download) end() error {
	if d.asJSON {
		_, err := io.WriteString(d.w, "]\n")
		return err
	}
	d.csv.Flush()
	return d.csv.Error()
}
