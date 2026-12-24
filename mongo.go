package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/connstring"
)

// mongoDB shows a collection as a table whose columns are the top-level fields
// found in a sample. Nested values are shown, and edited, as JSON.
type mongoDB struct {
	c      *mongo.Client
	name   string
	host   string
	user   string
	atomic bool // transactions need a replica set

	mu     sync.Mutex
	shapes map[Target]*mongoShape
}

const (
	mongoSample = 100 // documents read to find a collection's fields
	mongoPool   = 6   // connections

	mongoCountWait = time.Second // how long a page waits for its total
)

var mongoSystem = []string{"admin", "config", "local"}

func openMongo(ctx context.Context, url string) (*mongoDB, error) {
	cs, err := connstring.ParseAndValidate(url)
	if err != nil {
		return nil, err
	}
	opt := options.Client().ApplyURI(url).SetServerSelectionTimeout(15 * time.Second).SetMaxPoolSize(mongoPool).
		SetMaxConnIdleTime(3 * time.Minute) // before a router drops them silently
	if len(cs.Compressors) == 0 {
		opt.SetCompressors([]string{"zstd", "snappy", "zlib"}) // whole documents are sent, so this helps a lot
	}
	c, err := mongo.Connect(opt)
	if err != nil {
		return nil, err
	}
	m := &mongoDB{c: c, name: cs.Database, host: strings.Join(cs.Hosts, ","), user: cs.Username, shapes: map[Target]*mongoShape{}}
	var hello struct {
		SetName string `bson:"setName"`
		Msg     string `bson:"msg"`
	}
	if err := c.Database("admin").RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err != nil {
		return nil, err
	}
	m.atomic = hello.SetName != "" || hello.Msg == "isdbgrid"
	// A new connection takes several round trips. Open a few before they are needed.
	for range mongoPool - 1 {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			c.Ping(ctx, nil)
		}()
	}
	if m.name == "" {
		m.name = "test"
		names, _ := m.databases(ctx)
		if len(names) > 0 {
			m.name = names[0]
		}
	}
	return m, nil
}

func (m *mongoDB) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	m.c.Disconnect(ctx)
}

func (m *mongoDB) Traits() Traits {
	return Traits{
		ID: "mongodb", Lang: "Query",
		Groups: []Group{{"tables", "Collections", "table"}, {"views", "Views", "view"}},
		Tabs: map[string][]string{
			"":      {"Overview", "SQL"},
			"table": {"Browse", "Structure", "SQL", "Export", "Info"},
			"view":  {"Browse", "Structure", "SQL", "Export", "Definition"},
		},
		Editable: []string{"table"}, Search: true, Sort: true, Documents: true,
		Ops:      []string{"=", "!=", "<", ">", "<=", ">=", "like", "ilike", "is null", "is not null"},
		Explain:  []string{"Explain", "Analyze"},
		Template: "db.getCollection({table}).find({}).limit(100)", Quote: `"`,
		Starter: "db.getCollectionNames()", DefaultSchema: m.name, Sizes: true,
		Hint: "mongosh style, such as db.users.find({age: {$gt: 30}}).sort({name: 1}), or any command, such as {dbStats: 1}.",
	}
}

func (m *mongoDB) databases(ctx context.Context) ([]string, error) {
	names, err := m.c.ListDatabaseNames(ctx, bson.D{})
	return slices.DeleteFunc(names, func(n string) bool { return slices.Contains(mongoSystem, n) && n != m.name }), err
}

func (m *mongoDB) Info(ctx context.Context) (*Info, error) {
	info := &Info{Product: "MongoDB", Host: m.host, User: m.user, Current: m.name, Counted: "collections"}
	if info.User == "" {
		info.User = "anonymous"
	}
	err := together(ctx, func(ctx context.Context) error {
		var build struct{ Version string }
		err := m.c.Database("admin").RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Decode(&build)
		info.Version = build.Version
		return err
	}, func(ctx context.Context) error {
		info.Databases, _ = m.databases(ctx) // users of one database may not list the others
		return nil
	}, func(ctx context.Context) error {
		names, err := m.collections(ctx, m.name)
		info.Tables = len(names)
		return err
	})
	if !slices.Contains(info.Databases, m.name) {
		info.Databases = append(info.Databases, m.name)
	}
	return info, err
}

type mongoCollection struct {
	Name    string
	Type    string
	Options bson.D
}

// collections lists names and types.
func (m *mongoDB) collections(ctx context.Context, db string) ([]mongoCollection, error) {
	cur, err := m.c.Database(db).ListCollections(ctx, bson.D{}, options.ListCollections().SetNameOnly(true).SetAuthorizedCollections(true))
	if err != nil {
		return nil, err
	}
	var out []mongoCollection
	err = cur.All(ctx, &out)
	out = slices.DeleteFunc(out, func(c mongoCollection) bool { return strings.HasPrefix(c.Name, "system.") })
	slices.SortFunc(out, func(a, b mongoCollection) int { return strings.Compare(a.Name, b.Name) })
	return out, err
}

// options are the settings a collection or view was created with.
func (m *mongoDB) options(ctx context.Context, t Target) (bson.D, error) {
	cur, err := m.c.Database(t.DB).ListCollections(ctx, bson.D{{Key: "name", Value: t.Table}})
	if err != nil {
		return nil, err
	}
	var out []mongoCollection
	if err := cur.All(ctx, &out); err != nil || len(out) == 0 {
		return nil, err
	}
	return out[0].Options, nil
}

func (m *mongoDB) stats(ctx context.Context, t Target) (bson.M, error) {
	cur, err := m.coll(t).Aggregate(ctx, bson.A{bson.D{{Key: "$collStats", Value: bson.D{{Key: "storageStats", Value: bson.D{}}}}}})
	if err != nil {
		return nil, err
	}
	var out []struct {
		StorageStats bson.M `bson:"storageStats"`
	}
	if err := cur.All(ctx, &out); err != nil || len(out) == 0 {
		return nil, err
	}
	sum := out[0].StorageStats
	for _, shard := range out[1:] {
		for k, v := range shard.StorageStats {
			a, ok1 := toInt(sum[k])
			b, ok2 := toInt(v)
			if ok1 && ok2 {
				sum[k] = a + b
			}
		}
	}
	return sum, nil
}

func (m *mongoDB) coll(t Target) *mongo.Collection {
	return m.c.Database(t.DB).Collection(t.Table)
}

func (m *mongoDB) Tree(ctx context.Context, db string) (any, error) {
	colls, err := m.collections(ctx, db)
	if err != nil {
		return nil, err
	}
	schema := Schema{Name: db, Tables: []Object{}}
	for _, c := range colls {
		if c.Type == "view" {
			schema.Views = append(schema.Views, Object{Name: c.Name})
		} else {
			schema.Tables = append(schema.Tables, Object{Name: c.Name})
		}
	}
	return []Schema{schema}, nil
}

// Sizes takes one request for each collection, so the page asks for it after
// the tree is shown.
func (m *mongoDB) Sizes(ctx context.Context, db string) ([]Object, error) {
	colls, err := m.collections(ctx, db)
	if err != nil {
		return nil, err
	}
	colls = slices.DeleteFunc(colls, func(c mongoCollection) bool { return c.Type == "view" })
	out := make([]Object, min(len(colls), 200))
	next := make(chan int, len(out))
	for i := range out {
		out[i].Name = colls[i].Name
		next <- i
	}
	close(next)
	worker := func(ctx context.Context) error {
		for i := range next {
			s, err := m.stats(ctx, Target{DB: db, Table: out[i].Name})
			if err != nil { // may not be allowed
				continue
			}
			if n, ok := toInt(s["count"]); ok {
				out[i].Rows = &n
			}
			if n, ok := toInt(s["storageSize"]); ok {
				indexes, _ := toInt(s["totalIndexSize"])
				out[i].Size = ptr(n + indexes)
			}
		}
		return nil
	}
	return out, together(ctx, worker, worker, worker) // leaves connections free for browsing
}

// ---------- values ----------

func typeName(v any) string {
	switch v := v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case int32:
		return "int"
	case int64:
		return "long"
	case float64:
		return "double"
	case bool:
		return "bool"
	case bson.ObjectID:
		return "objectId"
	case bson.DateTime:
		return "date"
	case bson.Decimal128:
		return "decimal"
	case bson.D:
		return "object"
	case bson.A:
		return "array"
	case bson.Binary:
		if v.Subtype == 4 && len(v.Data) == 16 {
			return "uuid"
		}
		return "binData"
	case bson.Regex:
		return "regex"
	default:
		return strings.ToLower(strings.TrimPrefix(fmt.Sprintf("%T", v), "bson."))
	}
}

func extJSON(v any) string {
	b, err := bson.MarshalExtJSON(bson.D{{Key: "v", Value: v}}, false, false)
	if err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimSuffix(strings.TrimPrefix(string(b), `{"v":`), "}")
}

// mongoText is how a value looks in the grid.
func mongoText(v any) any {
	switch v := v.(type) {
	case nil:
		return nil
	case string:
		return v
	case bson.ObjectID:
		return v.Hex()
	case bson.DateTime:
		return v.Time().UTC().Format("2006-01-02T15:04:05.000Z")
	case bson.Decimal128:
		return v.String()
	case bson.Binary:
		if typeName(v) == "uuid" {
			h := hex.EncodeToString(v.Data)
			return strings.Join([]string{h[:8], h[8:12], h[12:16], h[16:20], h[20:]}, "-")
		}
	}
	return extJSON(v)
}

func parseUUID(s string) (bson.Binary, error) {
	b, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil || len(b) != 16 {
		return bson.Binary{}, fmt.Errorf("%q is not a UUID", s)
	}
	return bson.Binary{Subtype: 4, Data: b}, nil
}

// parseAs reads text typed over a value of type typ. An unknown type is guessed.
func parseAs(text, typ string) (any, error) {
	wrong := func(err error) error {
		if err == nil {
			return nil
		}
		return fmt.Errorf("%q is not a valid %s. To change the type, edit the document as JSON", text, typ)
	}
	switch typ {
	case "string":
		return text, nil
	case "int", "long", "double":
		v, err := number(strings.TrimSpace(text))
		if err != nil {
			return nil, wrong(err)
		}
		return retype(v, map[string]any{"int": int32(0), "long": int64(0), "double": 0.0}[typ]), nil
	case "decimal":
		v, err := bson.ParseDecimal128(text)
		return v, wrong(err)
	case "bool":
		v, err := strconv.ParseBool(text)
		return v, wrong(err)
	case "objectId":
		v, err := bson.ObjectIDFromHex(text)
		return v, wrong(err)
	case "date":
		return parseDate(text)
	case "uuid":
		return parseUUID(text)
	case "", "null":
		if v, err := parseValue(text); err == nil {
			return v, nil
		}
		return text, nil
	default:
		return parseValue(text)
	}
}

// retype keeps the number types of the old value. JSON has one kind of number,
// so without this an edit would turn a long or a double into an int.
func retype(v, old any) any {
	switch o := old.(type) {
	case int64:
		if n, ok := v.(int32); ok {
			return int64(n)
		}
	case float64:
		switch n := v.(type) {
		case int32:
			return float64(n)
		case int64:
			return float64(n)
		}
	case bson.D:
		if d, ok := v.(bson.D); ok {
			for i, e := range d {
				for _, x := range o {
					if x.Key == e.Key {
						d[i].Value = retype(e.Value, x.Value)
					}
				}
			}
		}
	case bson.A:
		if a, ok := v.(bson.A); ok {
			for i := range a {
				if i < len(o) {
					a[i] = retype(a[i], o[i])
				}
			}
		}
	}
	return v
}

// candidates are the values a piece of text may stand for: "5" matches both the
// number and the string.
func candidates(text string) bson.A {
	out := bson.A{text}
	if id, err := bson.ObjectIDFromHex(text); err == nil {
		out = append(out, id)
	}
	if d, err := parseDate(text); err == nil {
		out = append(out, d)
	}
	if u, err := parseUUID(text); err == nil && strings.Contains(text, "-") {
		out = append(out, u)
	}
	if v, err := parseValue(text); err == nil && v != nil {
		if _, same := v.(string); !same {
			out = append(out, v)
		}
	}
	return out
}

// ---------- browsing ----------

type mongoField struct {
	name  string
	types map[string]int
	seen  int
}

func (f mongoField) typ() string {
	var names []string
	for t := range f.types {
		if t != "null" {
			names = append(names, t)
		}
	}
	slices.SortFunc(names, func(a, b string) int {
		if d := f.types[b] - f.types[a]; d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	if len(names) == 0 {
		return "null"
	}
	return strings.Join(names, " | ")
}

// fieldsOf merges the top-level fields of documents, in order of appearance,
// into the fields already known.
func fieldsOf(known []mongoField, docs []bson.D) []mongoField {
	named := make([][][]string, len(docs))
	for i, d := range docs {
		for _, e := range d {
			named[i] = append(named[i], []string{e.Key, typeName(e.Value)})
		}
	}
	return mergeFields(known, named)
}

// mergeFields does the same for documents given as [name, type] pairs.
func mergeFields(known []mongoField, docs [][][]string) []mongoField {
	out := slices.Clone(known)
	at := map[string]int{}
	for i, f := range out {
		out[i].types = maps.Clone(f.types) // known may be shared
		at[f.name] = i
	}
	for _, d := range docs {
		prev := -1
		for _, e := range d {
			i, ok := at[e[0]]
			if !ok {
				// Insert after the field that precedes it in this document.
				i = prev + 1
				out = slices.Insert(out, i, mongoField{name: e[0], types: map[string]int{}})
				for k, v := range at {
					if v >= i {
						at[k] = v + 1
					}
				}
				at[e[0]] = i
			}
			out[i].types[e[1]]++
			out[i].seen++
			prev = i
		}
	}
	if i, ok := at["_id"]; ok && i > 0 {
		id := out[i]
		out = slices.Insert(slices.Delete(out, i, i+1), 0, id)
	}
	return out
}

// mongoShape is what a sample of documents says about a collection.
type mongoShape struct {
	fields  []mongoField
	sampled int
	err     error
	at      time.Time
	ready   chan struct{}
}

// shape samples a collection. The result is kept for a minute, so that paging
// does not sample again, and requests made together share one sample.
func (m *mongoDB) shape(ctx context.Context, t Target) (*mongoShape, error) {
	for {
		m.mu.Lock()
		s := m.shapes[t]
		if s == nil || time.Since(s.at) > time.Minute {
			s = &mongoShape{at: time.Now(), ready: make(chan struct{})}
			m.shapes[t] = s
			m.mu.Unlock()
			s.fields, s.sampled, s.err = m.sample(ctx, t)
			if s.err != nil {
				m.forget(t, s)
			}
			close(s.ready)
			return s, s.err
		}
		m.mu.Unlock()
		select {
		case <-s.ready:
			if s.err == nil {
				return s, nil
			}
			m.forget(t, s) // the request that was sampling may have been cancelled: try again
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (m *mongoDB) forget(t Target, s *mongoShape) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shapes[t] == s {
		delete(m.shapes, t)
	}
}

// changed drops every sample, after data may have changed.
func (m *mongoDB) changed() {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.shapes)
}

// mongoNames makes the server send the name and type of each field, not the
// values, which can be large. $type does not tell UUIDs from other binary data,
// but binary values are ordered by length, then subtype, then content.
var mongoNames = func() bson.D {
	uuid := func(fill byte) bson.Binary { return bson.Binary{Subtype: 4, Data: bytes.Repeat([]byte{fill}, 16)} }
	typ := bson.D{{Key: "$type", Value: "$$this.v"}}
	return bson.D{{Key: "_id", Value: 0}, {Key: "f", Value: bson.D{{Key: "$map", Value: bson.D{
		{Key: "input", Value: bson.D{{Key: "$objectToArray", Value: "$$ROOT"}}},
		{Key: "in", Value: bson.A{"$$this.k", bson.D{{Key: "$cond", Value: bson.A{
			bson.D{{Key: "$and", Value: bson.A{
				bson.D{{Key: "$eq", Value: bson.A{typ, "binData"}}},
				bson.D{{Key: "$gte", Value: bson.A{"$$this.v", uuid(0)}}},
				bson.D{{Key: "$lte", Value: bson.A{"$$this.v", uuid(0xff)}}},
			}}}, "uuid", typ,
		}}}}},
	}}}}}
}()

// sample reads documents from both ends, as old and new ones often differ.
func (m *mongoDB) sample(ctx context.Context, t Target) ([]mongoField, int, error) {
	read := func(ctx context.Context, n int, order any) ([][][]string, error) {
		opt := options.Find().SetLimit(int64(n)).SetProjection(mongoNames)
		if order != nil {
			opt.SetSort(order)
		}
		var named []struct{ F [][]string }
		cur, err := m.coll(t).Find(ctx, bson.D{}, opt)
		if err == nil {
			err = cur.All(ctx, &named)
		}
		var out [][][]string
		if err == nil {
			for _, d := range named {
				for _, f := range d.F {
					if f[1] != "objectId" && f[1] != "binData" {
						f[1] = strings.ToLower(f[1]) // as typeName does
					}
				}
				out = append(out, d.F)
			}
			return out, nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
		// Servers before 4.4 cannot do that: read whole documents.
		var docs []bson.D
		if cur, err = m.coll(t).Find(ctx, bson.D{}, opt.SetProjection(nil)); err != nil {
			return nil, err
		}
		if err := cur.All(ctx, &docs); err != nil {
			return nil, err
		}
		for _, d := range docs {
			var fields [][]string
			for _, e := range d {
				fields = append(fields, []string{e.Key, typeName(e.Value)})
			}
			out = append(out, fields)
		}
		return out, nil
	}
	if t.Kind == "view" {
		docs, err := read(ctx, mongoSample, nil)
		return mergeFields(nil, docs), len(docs), err
	}
	var first, last [][][]string
	err := together(ctx, func(ctx context.Context) (err error) {
		first, err = read(ctx, mongoSample/2, nil)
		return err
	}, func(ctx context.Context) error {
		last, _ = read(ctx, mongoSample/2, bson.D{{Key: "$natural", Value: -1}}) // clustered or time series collections may refuse
		return nil
	})
	if len(first) == mongoSample/2 {
		first = append(first, last...)
	}
	return mergeFields(nil, first), len(first), err
}

func (m *mongoDB) filter(q RowQuery, fields []mongoField) (bson.D, error) {
	and := bson.A{}
	for _, f := range q.Filters {
		if f.Column == "" || strings.HasPrefix(f.Column, "$") {
			return nil, fmt.Errorf("bad filter on %q", f.Column)
		}
		var cond any
		switch f.Op {
		case "=":
			cond = bson.D{{Key: "$in", Value: candidates(f.Value)}}
		case "!=":
			cond = bson.D{{Key: "$nin", Value: candidates(f.Value)}}
		case "is null":
			cond = nil
		case "is not null":
			cond = bson.D{{Key: "$ne", Value: nil}}
		case "like", "ilike":
			opts := "s"
			if f.Op == "ilike" {
				opts = "si"
			}
			pattern := strings.NewReplacer("%", ".*", "_", ".").Replace(regexp.QuoteMeta(f.Value))
			cond = bson.Regex{Pattern: "^" + pattern + "$", Options: opts}
		case "<", ">", "<=", ">=":
			op := map[string]string{"<": "$lt", ">": "$gt", "<=": "$lte", ">=": "$gte"}[f.Op]
			or := bson.A{} // each matches only values of its own type
			for _, v := range candidates(f.Value) {
				or = append(or, bson.D{{Key: f.Column, Value: bson.D{{Key: op, Value: v}}}})
			}
			and = append(and, bson.D{{Key: "$or", Value: or}})
			continue
		default:
			return nil, fmt.Errorf("bad filter on %q", f.Column)
		}
		and = append(and, bson.D{{Key: f.Column, Value: cond}})
	}
	if q.Search != "" {
		or := bson.A{}
		in := candidates(q.Search)
		for _, f := range fields {
			or = append(or, bson.D{{Key: f.name, Value: bson.Regex{Pattern: regexp.QuoteMeta(q.Search), Options: "i"}}})
			if len(in) > 1 {
				or = append(or, bson.D{{Key: f.name, Value: bson.D{{Key: "$in", Value: in}}}})
			}
		}
		if len(or) > 0 {
			and = append(and, bson.D{{Key: "$or", Value: or}})
		}
	}
	if len(and) == 0 {
		return bson.D{}, nil
	}
	return bson.D{{Key: "$and", Value: and}}, nil
}

func (m *mongoDB) Rows(ctx context.Context, t Target, q RowQuery) (*Page, error) {
	var fields []mongoField
	if q.Search != "" { // the search needs to know the fields
		shape, err := m.shape(ctx, t)
		if err != nil {
			return nil, err
		}
		fields = shape.fields
	}
	where, err := m.filter(q, fields)
	if err != nil {
		return nil, err
	}
	whole := len(where) == 0 && t.Kind != "view"
	opt := options.Find().SetSkip(int64(q.Offset)).SetLimit(int64(q.Limit) + 1).SetAllowDiskUse(true)
	if q.Sort != "" && !strings.HasPrefix(q.Sort, "$") {
		dir := 1
		if q.Desc {
			dir = -1
		}
		sort := bson.D{{Key: q.Sort, Value: dir}}
		if q.Sort != "_id" {
			sort = append(sort, bson.E{Key: "_id", Value: 1}) // keeps pages from shuffling
		}
		opt.SetSort(sort)
	} else if t.Kind != "view" {
		opt.SetSort(bson.D{{Key: "_id", Value: 1}})
	}

	var docs []bson.D
	var total int64
	var countErr error
	counting, stopCounting := context.WithCancel(ctx)
	defer stopCounting()
	err = together(ctx, func(ctx context.Context) error {
		cur, err := m.coll(t).Find(ctx, where, opt)
		if err == nil {
			err = cur.All(ctx, &docs)
		}
		if err != nil {
			stopCounting()
		} else if !whole {
			time.AfterFunc(mongoCountWait, stopCounting) // do not keep the rows waiting
		}
		return err
	}, func(ctx context.Context) error {
		shape, err := m.shape(ctx, t)
		if err != nil {
			stopCounting()
			return err
		}
		fields = shape.fields
		return nil
	}, func(context.Context) error {
		if whole {
			total, countErr = m.coll(t).EstimatedDocumentCount(counting)
		} else {
			total, countErr = m.coll(t).CountDocuments(counting, where, options.Count().SetLimit(countCap+1))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	more := len(docs) > q.Limit
	docs = docs[:min(len(docs), q.Limit)]
	res := documentRows(docs, fields, cellLimit)
	page := &Page{Columns: res.Columns, Rows: res.Rows, PK: []string{"_id"}, Offset: q.Offset, Limit: q.Limit}
	switch {
	case countErr == nil:
		page.Capped = !whole && total > countCap
		page.count(total, !page.Capped)
	case !more && (len(docs) > 0 || q.Offset == 0): // this is the last page
		page.count(int64(q.Offset+len(docs)), true)
	case counting.Err() == nil:
		return nil, countErr
	}
	page.More = more
	return page, nil
}

// documentRows lays documents out as a table, with the known fields and any others.
func documentRows(docs []bson.D, known []mongoField, limit int) *Result {
	res := &Result{Columns: []Column{}, Rows: [][]any{}}
	at := map[string]int{}
	for i, f := range fieldsOf(known, docs) {
		res.Columns = append(res.Columns, Column{f.name, f.typ()})
		at[f.name] = i
	}
	for _, d := range docs {
		row := make([]any, len(res.Columns))
		for _, e := range d {
			v := mongoText(e.Value)
			if s, ok := v.(string); ok {
				v = clip([]byte(s), limit)
			}
			row[at[e.Key]] = v
		}
		res.Rows = append(res.Rows, row)
	}
	return res
}

func (m *mongoDB) Structure(ctx context.Context, t Target) (any, error) {
	var (
		shape    *mongoShape
		stats    bson.M
		statsErr error
		indexes  []bson.D
		settings bson.D
	)
	ask := []func(context.Context) error{func(ctx context.Context) (err error) {
		shape, err = m.shape(ctx, t)
		return err
	}}
	if t.Kind != "view" {
		ask = append(ask, func(ctx context.Context) error {
			stats, statsErr = m.stats(ctx, t) // may not be allowed
			return nil
		}, func(ctx context.Context) error {
			cur, err := m.coll(t).Indexes().List(ctx)
			if err != nil {
				return err
			}
			return cur.All(ctx, &indexes)
		}, func(ctx context.Context) error {
			settings, _ = m.options(ctx, t)
			return nil
		})
	}
	if err := together(ctx, ask...); err != nil {
		return nil, err
	}
	out := newStructure()
	out.PK = []string{"_id"}
	for _, f := range shape.fields {
		c := Field{Name: f.name, Type: f.typ(), Locked: f.name == "_id"}
		if c.Locked {
			c.Default = ptr("ObjectId()")
		} else if f.seen < shape.sampled {
			c.Comment = fmt.Sprintf("in %d of %d sampled documents", f.seen, shape.sampled)
		}
		out.Columns = append(out.Columns, c)
	}
	if len(out.Columns) == 0 {
		out.Columns = append(out.Columns, Field{Name: "_id", Type: "objectId", Locked: true, Default: ptr("ObjectId()")})
	}
	if t.Kind == "view" {
		return out, nil
	}
	sizes, _ := stats["indexSizes"].(bson.D)
	for _, i := range indexes {
		var ix Index
		def := bson.D{}
		for _, e := range i {
			switch e.Key {
			case "name":
				ix.Name, _ = e.Value.(string)
			case "v":
			default:
				def = append(def, e)
			}
		}
		ix.Def = extJSON(def)
		for _, s := range sizes {
			if n, ok := toInt(s.Value); ok && s.Key == ix.Name {
				ix.Size = &n
			}
		}
		out.Indexes = append(out.Indexes, ix)
	}
	for _, e := range settings {
		out.Constraints = append(out.Constraints, Constraint{e.Key, extJSON(e.Value)})
	}
	if statsErr == nil {
		for _, s := range [][2]string{{"count", "documents"}, {"avgObjSize", "averageDocumentBytes"}, {"size", "dataBytes"},
			{"storageSize", "storageBytes"}, {"totalIndexSize", "indexBytes"}, {"nindexes", "indexes"}, {"capped", "capped"}} {
			if v, ok := stats[s[0]]; ok {
				if n, ok := toInt(v); ok {
					v = n
				}
				out.Stats = append(out.Stats, [2]any{s[1], v})
			}
		}
	}
	return out, nil
}

func (m *mongoDB) Diagram(context.Context, string, string) (any, error) {
	return nil, errors.New("MongoDB collections have no declared relations to draw")
}

func (m *mongoDB) Definition(ctx context.Context, t Target, _ string) (any, error) {
	settings, err := m.options(ctx, t)
	if err != nil {
		return nil, err
	}
	b, err := bson.MarshalExtJSONIndent(settings, false, false, "", "  ")
	return string(b), err
}

// find returns the one document whose _id is shown as the given text.
func (m *mongoDB) find(ctx context.Context, t Target, key map[string]*string) (bson.D, error) {
	id := key["_id"]
	if id == nil {
		return nil, errors.New("missing _id")
	}
	cur, err := m.coll(t).Find(ctx, bson.D{{Key: "_id", Value: bson.D{{Key: "$in", Value: candidates(*id)}}}}, options.Find().SetLimit(2))
	if err != nil {
		return nil, err
	}
	var docs []bson.D
	if err := cur.All(ctx, &docs); err != nil {
		return nil, err
	}
	switch len(docs) {
	case 0:
		return nil, fmt.Errorf("the document %s no longer exists", *id)
	case 1:
		return docs[0], nil
	}
	return nil, fmt.Errorf("two documents have an _id shown as %s (a number and a string, for example); use the Query tab", *id)
}

func lookup(d bson.D, key string) (any, bool) {
	for _, e := range d {
		if e.Key == key {
			return e.Value, true
		}
	}
	return nil, false
}

func (m *mongoDB) Row(ctx context.Context, t Target, key map[string]*string) (*Result, error) {
	doc, err := m.find(ctx, t, key)
	if err != nil {
		return nil, err
	}
	res := documentRows([]bson.D{doc}, nil, 0)
	b, err := bson.MarshalExtJSONIndent(doc, false, false, "", "  ")
	res.Doc = string(b)
	return res, err
}

// ---------- editing ----------

func parseDocument(text string) (bson.D, error) {
	v, err := parseValue(text)
	if err != nil {
		return nil, err
	}
	d, ok := v.(bson.D)
	if !ok {
		return nil, errors.New("a document must be a JSON object")
	}
	return d, nil
}

// Change prepares every write first, so typing mistakes never leave a batch
// half done. A replica set then runs them in one transaction.
func (m *mongoDB) Change(ctx context.Context, t Target, changes []rowChange) error {
	defer m.changed()
	shape, err := m.shape(ctx, t)
	if err != nil {
		return err
	}
	types := map[string]string{}
	for _, f := range shape.fields {
		types[f.name], _, _ = strings.Cut(f.typ(), " | ")
	}
	coll := m.coll(t)
	var writes []mongoWrite
	for _, ch := range changes {
		w, err := m.prepare(ctx, coll, t, types, ch)
		if err != nil {
			return fmt.Errorf("could not %s document, nothing was saved: %w", ch.Action, err)
		}
		writes = append(writes, w)
	}
	if !m.atomic || len(writes) == 1 {
		return runWrites(ctx, writes)
	}
	session, err := m.c.StartSession()
	if err != nil {
		return err
	}
	defer session.EndSession(context.Background())
	_, err = session.WithTransaction(ctx, func(ctx context.Context) (any, error) {
		for _, w := range writes {
			if _, err := w(ctx); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	if err != nil {
		return fmt.Errorf("nothing was saved: %w", err)
	}
	return nil
}

// A mongoWrite saves one edit and returns how to take it back.
type mongoWrite func(context.Context) (undo func(context.Context) error, err error)

// runWrites saves edits one by one. If one fails, the earlier ones are undone,
// newest first: a server without transactions cannot do it for us.
func runWrites(ctx context.Context, writes []mongoWrite) error {
	var undos []func(context.Context) error
	for _, w := range writes {
		undo, err := w(ctx)
		if err == nil {
			undos = append(undos, undo)
			continue
		}
		// Undo even if the request was cancelled or ran out of time.
		back, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		for i := len(undos) - 1; i >= 0; i-- {
			if undoErr := undos[i](back); undoErr != nil {
				left := make([]int, i+1)
				for n := range left {
					left[n] = n
				}
				return &partialError{applied: left, err: fmt.Errorf("%w\nUndoing also failed: %v", err, undoErr)}
			}
		}
		return fmt.Errorf("nothing was saved: %w", err)
	}
	return nil
}

// unchanged matches a document only while it is exactly as we saved it, so that
// undoing never overwrites somebody else's edit.
func unchanged(id any, doc bson.D) bson.D {
	whole := bson.D{{Key: "_id", Value: id}}
	for _, e := range doc {
		if e.Key != "_id" { // the server stores _id first
			whole = append(whole, e)
		}
	}
	return bson.D{{Key: "_id", Value: id}, {Key: "$expr", Value: bson.D{{Key: "$eq", Value: bson.A{"$$ROOT", bson.D{{Key: "$literal", Value: whole}}}}}}}
}

func undone(n int64, err error) error {
	if err == nil && n != 1 {
		err = errors.New("the document was changed by someone else in the meantime")
	}
	return err
}

func (m *mongoDB) prepare(ctx context.Context, coll *mongo.Collection, t Target, types map[string]string, ch rowChange) (mongoWrite, error) {
	if ch.Action == "insert" {
		doc := bson.D{}
		if ch.Doc != "" {
			d, err := parseDocument(ch.Doc)
			if err != nil {
				return nil, err
			}
			doc = d
		}
		names := make([]string, 0, len(ch.Values))
		for name := range ch.Values {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			var v any
			if text := ch.Values[name]; text != nil {
				var err error
				if v, err = parseAs(*text, types[name]); err != nil {
					return nil, fmt.Errorf("%s: %w", name, err)
				}
			}
			doc = append(doc, bson.E{Key: name, Value: v})
		}
		id, ok := lookup(doc, "_id")
		if !ok {
			id = bson.NewObjectID()
			doc = append(bson.D{{Key: "_id", Value: id}}, doc...)
		}
		return func(ctx context.Context) (func(context.Context) error, error) {
			_, err := coll.InsertOne(ctx, doc)
			return func(ctx context.Context) error {
				res, err := coll.DeleteOne(ctx, unchanged(id, doc))
				if err != nil {
					return err
				}
				return undone(res.DeletedCount, nil)
			}, err
		}, nil
	}

	old, err := m.find(ctx, t, ch.Key)
	if err != nil {
		return nil, err
	}
	id, _ := lookup(old, "_id")
	byID := bson.D{{Key: "_id", Value: id}}
	gone := func(err error) error {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return fmt.Errorf("the document %v no longer exists", mongoText(id))
		}
		return err
	}
	// Each write also returns the document as it was, which is what undoing needs.
	restore := func(before, after bson.D) func(context.Context) error {
		return func(ctx context.Context) error {
			res, err := coll.ReplaceOne(ctx, unchanged(id, after), before)
			if err != nil {
				return err
			}
			return undone(res.MatchedCount, nil)
		}
	}
	switch ch.Action {
	case "delete":
		return func(ctx context.Context) (func(context.Context) error, error) {
			var before bson.D
			err := coll.FindOneAndDelete(ctx, byID).Decode(&before)
			return func(ctx context.Context) error { _, err := coll.InsertOne(ctx, before); return err }, gone(err)
		}, nil
	case "replace":
		doc, err := parseDocument(ch.Doc)
		if err != nil {
			return nil, err
		}
		doc = retype(doc, old).(bson.D)
		if v, ok := lookup(doc, "_id"); ok && extJSON(v) != extJSON(id) {
			return nil, errors.New("_id cannot be changed; add a new document instead")
		}
		return func(ctx context.Context) (func(context.Context) error, error) {
			var before bson.D
			err := coll.FindOneAndReplace(ctx, byID, doc).Decode(&before)
			return restore(before, doc), gone(err)
		}, nil
	case "update":
		set := bson.D{}
		for _, name := range slices.Sorted(maps.Keys(ch.Values)) { // $set adds new fields in name order
			text := ch.Values[name]
			if name == "_id" {
				return nil, errors.New("_id cannot be changed; add a new document instead")
			}
			if strings.Contains(name, ".") || strings.HasPrefix(name, "$") {
				return nil, fmt.Errorf("the field %q has a special name; edit the document as JSON", name)
			}
			var v any
			if text != nil {
				before, exists := lookup(old, name)
				typ := types[name]
				if exists && before != nil {
					typ = typeName(before)
				}
				if v, err = parseAs(*text, typ); err != nil {
					return nil, fmt.Errorf("%s: %w", name, err)
				}
				v = retype(v, before)
			}
			set = append(set, bson.E{Key: name, Value: v})
		}
		if len(set) == 0 {
			nothing := func(context.Context) error { return nil }
			return func(context.Context) (func(context.Context) error, error) { return nothing, nil }, nil
		}
		return func(ctx context.Context) (func(context.Context) error, error) {
			var before bson.D
			err := coll.FindOneAndUpdate(ctx, byID, bson.D{{Key: "$set", Value: set}}).Decode(&before)
			after := slices.Clone(before)
			for _, e := range set {
				if i := slices.IndexFunc(after, func(x bson.E) bool { return x.Key == e.Key }); i >= 0 {
					after[i] = e
				} else {
					after = append(after, e)
				}
			}
			return restore(before, after), gone(err)
		}, nil
	}
	return nil, errors.New("unknown action")
}

func (m *mongoDB) Export(ctx context.Context, t Target, q RowQuery, out *download) error {
	shape, err := m.shape(ctx, t)
	if err != nil {
		return err
	}
	where, err := m.filter(q, shape.fields)
	if err != nil {
		return err
	}
	var names []string
	at := map[string]int{}
	if !out.asJSON {
		// The header comes first, so find every field name before the rows.
		cur, err := m.coll(t).Aggregate(ctx, bson.A{
			bson.D{{Key: "$match", Value: where}},
			bson.D{{Key: "$project", Value: bson.D{{Key: "_id", Value: 0}, {Key: "f", Value: bson.D{{Key: "$objectToArray", Value: "$$ROOT"}}}}}},
			bson.D{{Key: "$unwind", Value: "$f"}},
			bson.D{{Key: "$group", Value: bson.D{{Key: "_id", Value: "$f.k"}}}},
		}, options.Aggregate().SetAllowDiskUse(true))
		if err != nil {
			return err
		}
		var found []struct {
			Name string `bson:"_id"`
		}
		if err := cur.All(ctx, &found); err != nil {
			return err
		}
		for _, f := range shape.fields { // familiar order first
			names = append(names, f.name)
		}
		var rest []string
		for _, f := range found {
			if !slices.Contains(names, f.Name) {
				rest = append(rest, f.Name)
			}
		}
		names = slices.DeleteFunc(names, func(n string) bool {
			return !slices.ContainsFunc(found, func(f struct {
				Name string `bson:"_id"`
			}) bool {
				return f.Name == n
			})
		})
		slices.Sort(rest)
		names = append(names, rest...)
		for i, n := range names {
			at[n] = i
		}
	}
	cur, err := m.coll(t).Find(ctx, where)
	if err != nil {
		return err
	}
	defer cur.Close(context.Background())
	out.begin(names)
	for cur.Next(ctx) {
		var doc bson.D
		if err := cur.Decode(&doc); err != nil {
			return err
		}
		if out.asJSON {
			b, err := bson.MarshalExtJSON(doc, false, false)
			if err != nil {
				return err
			}
			if err := out.raw(b); err != nil {
				return err
			}
			continue
		}
		row := make([]any, len(names))
		for _, e := range doc {
			if i, ok := at[e.Key]; ok {
				row[i] = mongoText(e.Value)
			}
		}
		if err := out.row(row); err != nil {
			return err
		}
	}
	return cur.Err()
}

// ---------- editor ----------

// Commands that only read. Everything else is refused in read-only mode.
var mongoReads = []string{"find", "aggregate", "count", "distinct", "listCollections", "listIndexes", "listDatabases",
	"dbStats", "collStats", "explain", "ping", "hello", "buildInfo", "serverStatus", "connectionStatus", "hostInfo",
	"replSetGetStatus", "currentOp", "top", "validateDBMetadata"}

func mongoReadOnly(cmd bson.D) error {
	name := cmd[0].Key
	if !slices.Contains(mongoReads, name) {
		return fmt.Errorf("read-only mode: %s is not allowed", name)
	}
	if name == "explain" {
		inner, ok := cmd[0].Value.(bson.D)
		if !ok || len(inner) == 0 {
			return errors.New("explain needs a command")
		}
		return mongoReadOnly(inner)
	}
	if name == "aggregate" {
		for _, e := range cmd {
			if e.Key != "pipeline" {
				continue
			}
			stages, _ := e.Value.(bson.A)
			for _, s := range stages {
				d, _ := s.(bson.D)
				for _, op := range d {
					if op.Key == "$out" || op.Key == "$merge" {
						return fmt.Errorf("read-only mode: %s writes data", op.Key)
					}
				}
			}
		}
	}
	return nil
}

func (m *mongoDB) Query(ctx context.Context, db, text string, mode queryMode) (*Result, error) {
	if mode.Write {
		defer m.changed()
	}
	cmd, admin, verbosity, err := parseCommand(text)
	if err != nil {
		return nil, err
	}
	switch mode.Explain {
	case "Explain":
		verbosity = "queryPlanner"
	case "Analyze":
		verbosity = "executionStats"
	}
	if verbosity != "" && cmd[0].Key != "explain" {
		cmd = bson.D{{Key: "explain", Value: cmd}, {Key: "verbosity", Value: verbosity}}
	}
	if !mode.Write {
		if err := mongoReadOnly(cmd); err != nil {
			return nil, err
		}
	}
	if admin {
		db = "admin"
	}
	name := cmd[0].Key
	database := m.c.Database(db)
	switch name {
	case "find", "aggregate", "listCollections", "listIndexes":
		cur, err := database.RunCommandCursor(ctx, cmd)
		if err != nil {
			return nil, err
		}
		defer cur.Close(context.Background())
		var docs []bson.D
		more := false
		for cur.Next(ctx) {
			if len(docs) == sqlCap {
				more = true
				break
			}
			var d bson.D
			if err := cur.Decode(&d); err != nil {
				return nil, err
			}
			docs = append(docs, d)
		}
		if err := cur.Err(); err != nil {
			return nil, err
		}
		res := documentRows(docs, nil, cellLimit*10)
		res.Command, res.Truncated = fmt.Sprintf("%d documents", len(docs)), more
		return res, nil
	}
	var reply bson.D
	if err := database.RunCommand(ctx, cmd).Decode(&reply); err != nil {
		return nil, err
	}
	reply = slices.DeleteFunc(reply, func(e bson.E) bool {
		return e.Key == "$clusterTime" || e.Key == "operationTime" || e.Key == "electionId" || e.Key == "opTime"
	})
	if v, ok := lookup(reply, "writeErrors"); ok {
		n, _ := lookup(reply, "n")
		return nil, fmt.Errorf("%s: %v written, then: %s", name, n, extJSON(v))
	}
	if name == "explain" {
		reply = slices.DeleteFunc(reply, func(e bson.E) bool {
			return e.Key != "queryPlanner" && e.Key != "executionStats" && e.Key != "stages" && e.Key != "shards"
		})
		b, err := bson.MarshalExtJSONIndent(reply, false, false, "", "  ")
		return &Result{Columns: []Column{{"plan", "json"}}, Rows: [][]any{{string(b)}}, Command: "Plan"}, err
	}
	if values, ok := lookup(reply, "values"); ok && name == "distinct" {
		var docs []bson.D
		for _, v := range values.(bson.A) {
			docs = append(docs, bson.D{{Key: "value", Value: v}})
		}
		res := documentRows(docs[:min(len(docs), sqlCap)], nil, cellLimit*10)
		res.Command, res.Truncated = fmt.Sprintf("%d values", len(docs)), len(docs) > sqlCap
		return res, nil
	}
	res := documentRows([]bson.D{reply}, nil, cellLimit*10)
	res.Command = "OK"
	return res, nil
}
