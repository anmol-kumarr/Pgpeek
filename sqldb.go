package main

// Browsing and editing shared by the engines built on database/sql (MySQL and
// SQLite). Each supplies a dialect for what differs.

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

type dialect interface {
	quote(name string) string
	relation(t Target) string
	// fields loads what is needed to build safe queries against one relation.
	fields(ctx context.Context, q querier, t Target) (fields []Field, pk []string, estimate int64, err error)
	// cell is the select expression for a column, asText the same as text.
	cell(f Field, col string) string
	asText(f Field, col string) string
	// equals matches a column against text as shown in the grid.
	equals(f Field, col, text string) (cond string, arg any)
	// store converts text from the UI into a value for the column.
	store(f Field, text string) any
	emptyInsert(rel string) string
	tx(ctx context.Context, db string, write bool, fn func(querier) error) error
	// editor opens a connection for the user's own SQL; it is never reused.
	editor(ctx context.Context, db string, write bool) (*sql.Conn, func(), error)
	explain(text, kind string) string
	affected(ctx context.Context, conn *sql.Conn) string
}

type sqlCore struct{ d dialect }

var sqlOps = map[string]string{
	"=": "=", "!=": "<>", "<": "<", ">": ">", "<=": "<=", ">=": ">=",
	"like": "like", "is null": "is null", "is not null": "is not null",
}

var sqlOpList = []string{"=", "!=", "<", ">", "<=", ">=", "like", "is null", "is not null"}

func quoteWith(q, name string) string { return q + strings.ReplaceAll(name, q, q+q) + q }

func (c sqlCore) clauses(q RowQuery, fields []Field, pk []string) (where, order string, args []any, err error) {
	col := func(name string) string { return "t." + c.d.quote(name) }
	var conds []string
	for _, f := range q.Filters {
		op := sqlOps[f.Op]
		i := slices.IndexFunc(fields, func(x Field) bool { return x.Name == f.Column })
		if op == "" || i < 0 {
			return "", "", nil, fmt.Errorf("bad filter on %q", f.Column)
		}
		field, name := fields[i], col(f.Column)
		switch {
		case strings.HasPrefix(op, "is "):
			conds = append(conds, name+" "+op)
		case op == "like":
			conds = append(conds, c.d.asText(field, name)+" like ?")
			args = append(args, f.Value)
		case op == "=":
			cond, arg := c.d.equals(field, name, f.Value)
			conds, args = append(conds, cond), append(args, arg)
		default:
			conds, args = append(conds, name+" "+op+" ?"), append(args, c.d.store(field, f.Value))
		}
	}
	if q.Search != "" {
		pattern := "%" + strings.NewReplacer("|", "||", "%", "|%", "_", "|_").Replace(q.Search) + "%"
		var any []string
		for _, f := range fields {
			any = append(any, c.d.asText(f, col(f.Name))+" like ? escape '|'")
			args = append(args, pattern)
		}
		conds = append(conds, "("+strings.Join(any, " or ")+")")
	}
	if len(conds) > 0 {
		where = " where " + strings.Join(conds, " and ")
	}
	// A stable default order keeps pages from shuffling.
	var by []string
	if q.Sort != "" && slices.ContainsFunc(fields, func(f Field) bool { return f.Name == q.Sort }) {
		dir := " asc"
		if q.Desc {
			dir = " desc"
		}
		by = append(by, col(q.Sort)+dir)
	}
	for _, name := range pk {
		if name != q.Sort {
			by = append(by, col(name))
		}
	}
	if len(by) > 0 {
		order = " order by " + strings.Join(by, ", ")
	}
	return
}

func (c sqlCore) selectList(fields []Field) string {
	list := make([]string, len(fields))
	for i, f := range fields {
		name := c.d.quote(f.Name)
		list[i] = c.d.cell(f, "t."+name) + " as " + name
	}
	return strings.Join(list, ", ")
}

func (c sqlCore) Rows(ctx context.Context, t Target, q RowQuery) (*Page, error) {
	page := &Page{Offset: q.Offset, Limit: q.Limit}
	err := c.d.tx(ctx, t.DB, false, func(tx querier) error {
		fields, pk, estimate, err := c.d.fields(ctx, tx, t)
		if err != nil {
			return err
		}
		where, order, args, err := c.clauses(q, fields, pk)
		if err != nil {
			return err
		}
		from := " from " + c.d.relation(t) + " t" + where
		rows, err := tx.QueryContext(ctx, fmt.Sprintf("select %s%s%s limit %d offset %d",
			c.selectList(fields), from, order, q.Limit, q.Offset), args...)
		if err != nil {
			return err
		}
		res, err := collectSQL(rows, q.Limit, cellLimit, false)
		if err != nil {
			return err
		}
		for i := range res.Columns {
			res.Columns[i].Type = fields[i].Type
		}
		page.Columns, page.Rows, page.PK = res.Columns, res.Rows, append([]string{}, pk...)

		total, exact := estimate, false
		if where != "" || estimate <= countCap {
			if err := tx.QueryRowContext(ctx, fmt.Sprintf("select count(*) from (select 1 as x%s limit %d) s",
				from, countCap+1), args...).Scan(&total); err != nil {
				return err
			}
			exact = total <= countCap
			page.Capped = !exact
		}
		page.count(total, exact)
		return nil
	})
	return page, err
}

// keyWhere matches exactly one row by primary key.
func (c sqlCore) keyWhere(fields []Field, pk []string, key map[string]*string) (string, []any, error) {
	if len(pk) == 0 {
		return "", nil, errNoKey
	}
	var conds []string
	var args []any
	for _, name := range pk {
		v := key[name]
		if v == nil {
			return "", nil, fmt.Errorf("missing key column %q", name)
		}
		f := fields[slices.IndexFunc(fields, func(f Field) bool { return f.Name == name })]
		cond, arg := c.d.equals(f, c.d.quote(name), *v)
		conds, args = append(conds, cond), append(args, arg)
	}
	return " where " + strings.Join(conds, " and "), args, nil
}

func (c sqlCore) Row(ctx context.Context, t Target, key map[string]*string) (*Result, error) {
	var res *Result
	err := c.d.tx(ctx, t.DB, false, func(tx querier) error {
		fields, pk, _, err := c.d.fields(ctx, tx, t)
		if err != nil {
			return err
		}
		where, args, err := c.keyWhere(fields, pk, key)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "select "+c.selectList(fields)+" from "+c.d.relation(t)+" t"+where, args...)
		if err != nil {
			return err
		}
		res, err = collectSQL(rows, 1, 0, false)
		if err == nil && len(res.Rows) == 0 {
			err = errors.New("row not found")
		}
		return err
	})
	return res, err
}

func (c sqlCore) Change(ctx context.Context, t Target, changes []rowChange) error {
	return c.d.tx(ctx, t.DB, true, func(tx querier) error {
		fields, pk, _, err := c.d.fields(ctx, tx, t)
		if err != nil {
			return err
		}
		for _, ch := range changes {
			if err := c.apply(ctx, tx, c.d.relation(t), fields, pk, ch); err != nil {
				return fmt.Errorf("could not %s row, nothing was saved: %w", ch.Action, err)
			}
		}
		return nil
	})
}

func (c sqlCore) apply(ctx context.Context, tx querier, rel string, fields []Field, pk []string, ch rowChange) error {
	var cols, marks, sets []string
	var args []any
	for _, f := range fields {
		v, ok := ch.Values[f.Name]
		if !ok {
			continue
		}
		var arg any
		if v != nil {
			arg = c.d.store(f, *v)
		}
		args = append(args, arg)
		cols = append(cols, c.d.quote(f.Name))
		marks = append(marks, "?")
		sets = append(sets, c.d.quote(f.Name)+" = ?")
	}
	var stmt string
	switch ch.Action {
	case "insert":
		stmt = c.d.emptyInsert(rel)
		if len(cols) > 0 {
			stmt = fmt.Sprintf("insert into %s (%s) values (%s)", rel, strings.Join(cols, ", "), strings.Join(marks, ", "))
		}
	case "update", "delete":
		where, keys, err := c.keyWhere(fields, pk, ch.Key)
		if err != nil {
			return err
		}
		if ch.Action == "delete" {
			stmt, args = "delete from "+rel+where, keys
		} else if len(sets) == 0 {
			return nil
		} else {
			stmt, args = "update "+rel+" set "+strings.Join(sets, ", ")+where, append(args, keys...)
		}
	default:
		return errors.New("unknown action")
	}
	res, err := tx.ExecContext(ctx, stmt, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("expected to change 1 row, would change %d", n)
	}
	return nil
}

func (c sqlCore) Query(ctx context.Context, db, text string, mode queryMode) (*Result, error) {
	conn, done, err := c.d.editor(ctx, db, mode.Write)
	if err != nil {
		return nil, err
	}
	defer done()
	if mode.Explain != "" {
		text = c.d.explain(text, mode.Explain)
	}
	rows, err := conn.QueryContext(ctx, text)
	if err != nil {
		return nil, err
	}
	res, err := collectSQL(rows, sqlCap, cellLimit*10, mode.Write)
	if err != nil {
		return nil, err
	}
	if len(res.Columns) > 0 {
		res.Command = fmt.Sprintf("%d rows", len(res.Rows))
	} else {
		res.Command = "OK"
		if mode.Write {
			res.Command = c.d.affected(ctx, conn)
		}
	}
	return res, nil
}

func (c sqlCore) Export(ctx context.Context, t Target, q RowQuery, out *download) error {
	return c.d.tx(ctx, t.DB, false, func(tx querier) error {
		fields, pk, _, err := c.d.fields(ctx, tx, t)
		if err != nil {
			return err
		}
		where, order, args, err := c.clauses(q, fields, pk)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "select "+c.selectList(fields)+" from "+c.d.relation(t)+" t"+where+order, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		names := make([]string, len(fields))
		for i, f := range fields {
			names[i] = f.Name
		}
		out.begin(names)
		return eachRow(rows, func(row []any) error {
			for i, v := range row {
				if s, ok := v.(string); ok && out.asJSON && isJSONValue(fields[i].Type, s) {
					row[i] = json.RawMessage(s)
				}
			}
			return out.row(row)
		})
	})
}

var (
	numericType = regexp.MustCompile(`(?i)^(tiny|small|medium|big)?int|^(integer|real|double|float|decimal|numeric)`)
	jsonNumber  = regexp.MustCompile(`^-?(0|[1-9]\d*)(\.\d+)?([eE][-+]?\d+)?$`)
)

// isJSONValue: numbers and JSON columns are exported without quotes.
func isJSONValue(typ, s string) bool {
	if strings.EqualFold(typ, "json") {
		return json.Valid([]byte(s))
	}
	return numericType.MatchString(typ) && jsonNumber.MatchString(s)
}

// eachRow calls fn with every row as nil or strings.
func eachRow(rows *sql.Rows, fn func([]any) error) error {
	types, err := rows.ColumnTypes()
	if err != nil {
		return err
	}
	raw, dest := make([]any, len(types)), make([]any, len(types))
	for i := range raw {
		dest[i] = &raw[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		row := make([]any, len(raw))
		for i, v := range raw {
			row[i] = sqlText(v, types[i].DatabaseTypeName())
		}
		if err := fn(row); err != nil {
			return err
		}
	}
	return rows.Err()
}

// collectSQL keeps at most max rows of the last result set. With drain, it
// reads everything, so that a whole script runs.
func collectSQL(rows *sql.Rows, max, limit int, drain bool) (*Result, error) {
	defer rows.Close()
	stop := errors.New("enough")
	res := &Result{Rows: [][]any{}}
	for {
		types, err := rows.ColumnTypes()
		if err != nil {
			return nil, err
		}
		cur := &Result{Rows: [][]any{}}
		for _, t := range types {
			cur.Columns = append(cur.Columns, Column{t.Name(), strings.ToLower(t.DatabaseTypeName())})
		}
		err = eachRow(rows, func(row []any) error {
			if len(cur.Rows) == max {
				cur.Truncated = true
				if drain {
					return nil
				}
				return stop
			}
			for i, v := range row {
				if s, ok := v.(string); ok {
					row[i] = clip([]byte(s), limit)
				}
			}
			cur.Rows = append(cur.Rows, row)
			return nil
		})
		if err != nil && err != stop {
			return nil, err
		}
		if len(cur.Columns) > 0 {
			res = cur
		}
		if err == stop || !rows.NextResultSet() {
			return res, rows.Err()
		}
	}
}

// sqlText formats a driver value for the grid.
func sqlText(v any, typ string) any {
	switch v := v.(type) {
	case nil:
		return nil
	case string:
		return v
	case []byte:
		if isBinary(typ) {
			return binaryText(v)
		}
		if typ == "" && !utf8.Valid(v) {
			return hexText(v)
		}
		return string(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float32:
		return strconv.FormatFloat(float64(v), 'g', -1, 32)
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	case time.Time:
		if typ == "DATE" && v.Equal(v.Truncate(24*time.Hour)) {
			return v.Format("2006-01-02")
		}
		if _, offset := v.Zone(); offset != 0 {
			return v.Format("2006-01-02 15:04:05.999999999-07:00")
		}
		return v.Format("2006-01-02 15:04:05.999999999")
	default:
		return fmt.Sprint(v)
	}
}

func isBinary(typ string) bool {
	typ = strings.ToUpper(typ)
	for _, s := range []string{"BLOB", "BINARY", "BIT", "GEOMETRY", "POINT", "POLYGON", "LINESTRING", "GEOMCOLLECTION", "VECTOR"} {
		if strings.Contains(typ, s) {
			return true
		}
	}
	return false
}

func hexText(b []byte) string { return "0x" + strings.ToUpper(hex.EncodeToString(b)) }

// binaryText shows bytes as text when they are plainly text, and as 0x...
// otherwise. parseBinary reverses it exactly.
func binaryText(b []byte) string {
	if utf8.Valid(b) && !bytes.HasPrefix(b, []byte("0x")) &&
		!bytes.ContainsFunc(b, func(r rune) bool { return r < ' ' && r != '\n' && r != '\t' && r != '\r' }) {
		return string(b)
	}
	return hexText(b)
}

func parseBinary(s string) []byte {
	if rest, ok := strings.CutPrefix(s, "0x"); ok {
		if b, err := hex.DecodeString(rest); err == nil {
			return b
		}
	}
	return []byte(s)
}

// discard closes a connection for good: the user's SQL may have changed its settings.
func discard(conn *sql.Conn) {
	conn.Raw(func(any) error { return driver.ErrBadConn })
	conn.Close()
}

// list runs a catalog query and returns its rows as text ("" for NULL).
func list(ctx context.Context, q querier, query string, args ...any) ([][]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]string
	err = eachRow(rows, func(row []any) error {
		rec := make([]string, len(row))
		for i, v := range row {
			rec[i], _ = v.(string)
		}
		out = append(out, rec)
		return nil
	})
	return out, err
}

func atoi(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// buildDiagram assembles a schema diagram from the fields of each table.
func buildDiagram(tables []string, load func(name string) (*Structure, error)) (*Diagram, error) {
	d := &Diagram{Tables: []DiagramTable{}, Links: []DiagramLink{}}
	for _, name := range tables {
		s, err := load(name)
		if err != nil {
			return nil, err
		}
		t := DiagramTable{Name: name, Columns: []DiagramColumn{}}
		for _, f := range s.Columns {
			t.Columns = append(t.Columns, DiagramColumn{Name: f.Name, Type: f.Type, PK: slices.Contains(s.PK, f.Name),
				FK: slices.ContainsFunc(s.FKs, func(k ForeignKey) bool { return slices.Contains(k.Columns, f.Name) })})
		}
		d.Tables = append(d.Tables, t)
		for _, k := range s.FKs {
			if slices.Contains(tables, k.Table) {
				d.Links = append(d.Links, DiagramLink{From: name, To: k.Table, Column: k.Columns[0]})
			}
		}
	}
	return d, nil
}
