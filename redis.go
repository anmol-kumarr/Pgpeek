package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	neturl "net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
)

// redisDB shows Redis in the shape the UI knows: a "table" is a group of keys
// (user:*), and a "key" is one key with its elements as rows.
type redisDB struct {
	opt     *redis.Options
	timeout time.Duration

	mu      sync.Mutex
	clients map[int]*redis.Client

	// Set for Redis Cluster. The second never repeats a command, for writing.
	cluster, once *redis.ClusterClient
}

const (
	redisScanCap  = 10_000 // keys or elements read to build one page
	redisGroupCap = 500
	redisAll      = "*"
)

func openRedis(ctx context.Context, url string, timeout time.Duration) (*redisDB, error) {
	url = strings.Replace(url, "valkey", "redis", 1)
	base, query, _ := strings.Cut(url, "?")
	params, err := neturl.ParseQuery(query)
	if err != nil {
		return nil, errors.New("the options after ? in the Redis URL could not be read")
	}
	ca := params.Get("tls-ca")
	if params.Del("tls-ca"); len(params) > 0 {
		base += "?" + params.Encode()
	}
	opt, err := redis.ParseURL(base)
	if err != nil {
		return nil, errors.New("the Redis URL could not be read; expected redis://user:password@host:6379/0")
	}
	opt.Protocol = 2 // replies keep the order redis-cli shows
	opt.PoolSize = 4
	opt.ContextTimeoutEnabled = true
	opt.ReadTimeout, opt.WriteTimeout = timeout, timeout
	opt.MaxRetries = -1 // never send a command twice
	opt.DisableIdentity = true
	redis.SetLogger(quietRedis{}) // errors are returned; keep them out of the status panel
	r := &redisDB{opt: opt, timeout: timeout, clients: map[int]*redis.Client{}}
	if ca != "" {
		conf, err := trust(ca)
		if err != nil {
			return nil, err
		}
		conf.ServerName, _, _ = net.SplitHostPort(opt.Addr)
		opt.TLSConfig = conf
	}
	first := r.client(strconv.Itoa(opt.DB))
	if err := first.Ping(ctx).Err(); err != nil {
		return nil, err
	}
	if redisInfo(first.Info(ctx, "cluster").Val())["cluster_enabled"] != "1" {
		return r, nil
	}
	r.cluster, r.once = r.newCluster(0), r.newCluster(-1)
	if err := r.cluster.ForEachMaster(ctx, func(ctx context.Context, c *redis.Client) error { return c.Ping(ctx).Err() }); err != nil {
		return nil, fmt.Errorf("this is a Redis Cluster, and not every node can be reached from here: %w", err)
	}
	return r, nil
}

func (r *redisDB) newCluster(redirects int) *redis.ClusterClient {
	return redis.NewClusterClient(&redis.ClusterOptions{
		Addrs: []string{r.opt.Addr}, Username: r.opt.Username, Password: r.opt.Password, TLSConfig: r.opt.TLSConfig,
		Protocol: 2, PoolSize: 4, ContextTimeoutEnabled: true, ReadTimeout: r.timeout, WriteTimeout: r.timeout,
		MaxRedirects: redirects, MaxRetries: -1, DisableIdentity: true,
	})
}

// reader serves browsing: one server, or a whole cluster.
func (r *redisDB) reader(db string) redis.UniversalClient {
	if r.cluster != nil {
		return r.cluster
	}
	return r.client(db)
}

func (r *redisDB) writer(db string) redis.UniversalClient {
	if r.once != nil {
		return r.once
	}
	return r.client(db)
}

type quietRedis struct{}

func (quietRedis) Printf(context.Context, string, ...any) {}

func (r *redisDB) client(db string) *redis.Client {
	n, err := strconv.Atoi(db)
	if err != nil {
		n = r.opt.DB
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.clients[n] == nil {
		opt := *r.opt
		opt.DB = n
		r.clients[n] = redis.NewClient(&opt)
	}
	return r.clients[n]
}

func (r *redisDB) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.clients {
		c.Close()
	}
	if r.cluster != nil {
		r.cluster.Close()
		r.once.Close()
	}
}

func (r *redisDB) Traits() Traits {
	return Traits{
		ID: "redis", Lang: "Commands",
		Groups: []Group{{"tables", "Key groups", "table"}},
		Tabs: map[string][]string{
			"": {"Overview", "SQL"}, "table": {"Browse", "SQL", "Export"}, "key": {"Browse", "Info", "SQL", "Export"},
		},
		Editable: []string{"table", "key"}, Search: true,
		Starter: "INFO server", DefaultSchema: "keys",
		Hint: "One command per line, as in redis-cli. The last reply is shown.",
	}
}

func (r *redisDB) Info(ctx context.Context) (*Info, error) {
	c := r.reader(strconv.Itoa(r.opt.DB))
	info := &Info{Product: "Redis", Host: r.opt.Addr, User: r.opt.Username, Current: strconv.Itoa(r.opt.DB), Counted: "keys"}
	if info.User == "" {
		info.User = "default"
	}
	server := redisInfo(c.Info(ctx, "server").Val())
	info.Version = server["redis_version"]
	if v := server["valkey_version"]; v != "" {
		info.Product, info.Version = "Valkey", v
	}
	size, err := c.DBSize(ctx).Result()
	info.Tables = int(size)
	count := 16
	if r.cluster != nil {
		count = 1
		info.Product += " Cluster"
	} else if v, err := c.ConfigGet(ctx, "databases").Result(); err == nil { // often not allowed on hosted Redis
		if n := atoi(v["databases"]); n > 0 {
			count = int(n)
		}
	}
	for i := range max(count, r.opt.DB+1) {
		info.Databases = append(info.Databases, strconv.Itoa(i))
	}
	return info, err
}

func redisInfo(text string) map[string]string {
	out := map[string]string{}
	for line := range strings.Lines(text) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok {
			out[k] = v
		}
	}
	return out
}

// ---------- reading ----------

// scan collects distinct names from SCAN and its relatives. It stops at limit
// (0 = none) and reports whether everything was seen.
func scan(ctx context.Context, limit int, next func(cursor uint64) ([]string, uint64, error), keep func(string) bool) ([]string, bool, error) {
	seen := map[string]bool{}
	out := []string{}
	start := time.Now()
	var cursor uint64
	for {
		names, cur, err := next(cursor)
		if err != nil {
			return nil, false, err
		}
		for _, n := range names {
			if !seen[n] && (keep == nil || keep(n)) {
				seen[n] = true
				out = append(out, n)
			}
		}
		if cursor = cur; cursor == 0 {
			return out, true, nil
		}
		if limit > 0 && (len(out) >= limit || time.Since(start) > 5*time.Second) {
			return out, false, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
	}
}

var globEscape = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`, `]`, `\]`)

// keys lists the keys of a group, sorted.
func (r *redisDB) keys(ctx context.Context, c redis.UniversalClient, group, search string, limit int) ([]string, bool, error) {
	prefix := strings.TrimSuffix(group, "*")
	keep := func(k string) bool { return strings.Contains(strings.ToLower(k), strings.ToLower(search)) }
	one := func(ctx context.Context, c redis.Cmdable) ([]string, bool, error) {
		return scan(ctx, limit, func(cur uint64) ([]string, uint64, error) {
			return c.Scan(ctx, cur, globEscape.Replace(prefix)+"*", 1000).Result()
		}, keep)
	}
	if r.cluster == nil {
		keys, complete, err := one(ctx, c)
		slices.Sort(keys)
		return keys, complete, err
	}
	// Each node of a cluster knows only its own keys.
	var mu sync.Mutex
	all, complete := []string{}, true
	err := r.cluster.ForEachMaster(ctx, func(ctx context.Context, node *redis.Client) error {
		keys, done, err := one(ctx, node)
		mu.Lock()
		defer mu.Unlock()
		all, complete = append(all, keys...), complete && done
		return err
	})
	slices.Sort(all)
	return slices.Compact(all), complete, err // a key being moved may be on two nodes
}

func (r *redisDB) Tree(ctx context.Context, db string) (any, error) {
	c := r.reader(db)
	size, err := c.DBSize(ctx).Result()
	if err != nil {
		return nil, err
	}
	keys, complete, err := r.keys(ctx, c, redisAll, "", redisScanCap)
	if err != nil {
		return nil, err
	}
	counts := map[string]int64{}
	for _, k := range keys {
		if i := strings.Index(k, ":"); i > 0 {
			counts[k[:i+1]]++
		}
	}
	groups := []Object{}
	for prefix, n := range counts {
		o := Object{Name: prefix + "*"}
		if complete {
			o.Rows = ptr(n)
		}
		groups = append(groups, o)
	}
	slices.SortFunc(groups, func(a, b Object) int { return strings.Compare(a.Name, b.Name) })
	groups = groups[:min(len(groups), redisGroupCap)]
	return []Schema{{Name: "keys", Tables: append([]Object{{Name: redisAll, Rows: &size}}, groups...)}}, nil
}

var redisKeyFields = []Field{
	{Name: "key", Type: "string", NotNull: true, Locked: true},
	{Name: "type", Type: "string", Generated: true},
	{Name: "ttl", Type: "seconds", Comment: "NULL: never expires"},
	{Name: "size", Type: "integer", Generated: true, Comment: "bytes of a string, otherwise the number of elements"},
	{Name: "value", Type: "string"},
}

// redisElements describes how the elements of each key type look as rows.
var redisElements = map[string]struct {
	fields []Field
	pk     []string
}{
	"string": {[]Field{{Name: "key", Type: "string", Locked: true, Generated: true}, {Name: "value", Type: "string", NotNull: true}}, []string{"key"}},
	"hash":   {[]Field{{Name: "field", Type: "string", NotNull: true, Locked: true}, {Name: "value", Type: "string", NotNull: true}}, []string{"field"}},
	// The value is part of the key: if the list moved, the edit is refused.
	"list":   {[]Field{{Name: "index", Type: "integer", Generated: true}, {Name: "value", Type: "string", NotNull: true}}, []string{"index", "value"}},
	"set":    {[]Field{{Name: "member", Type: "string", NotNull: true}}, []string{"member"}},
	"zset":   {[]Field{{Name: "member", Type: "string", NotNull: true, Locked: true}, {Name: "score", Type: "double", NotNull: true}}, []string{"member"}},
	"stream": {[]Field{{Name: "id", Type: "string", Locked: true, Comment: "leave empty for an automatic id"}, {Name: "fields", Type: "json", NotNull: true, Locked: true}}, []string{"id"}},
}

func (r *redisDB) keyType(ctx context.Context, c redis.Cmdable, key string) (string, error) {
	typ, err := c.Type(ctx, key).Result()
	if err == nil && typ == "none" {
		err = errors.New("this key no longer exists: it expired, was deleted, or its last element was removed")
	} else if _, ok := redisElements[typ]; err == nil && !ok {
		err = fmt.Errorf("pgpeek cannot show keys of type %s; use the Commands tab", typ)
	}
	return typ, err
}

func (r *redisDB) Structure(ctx context.Context, t Target) (any, error) {
	out := newStructure()
	if t.Kind != "key" {
		out.Columns, out.PK = redisKeyFields, []string{"key"}
		return out, nil
	}
	c := r.reader(t.DB)
	typ, err := r.keyType(ctx, c, t.Table)
	if err != nil {
		return nil, err
	}
	out.Columns, out.PK = redisElements[typ].fields, redisElements[typ].pk
	ttl := "never"
	if d := c.PTTL(ctx, t.Table).Val(); d > 0 {
		ttl = d.Round(time.Second).String()
	}
	out.Stats = [][2]any{{"type", typ}, {"encoding", c.ObjectEncoding(ctx, t.Table).Val()}, {"expires in", ttl},
		{"memoryBytes", c.MemoryUsage(ctx, t.Table).Val()}}
	return out, nil
}

func (r *redisDB) Diagram(context.Context, string, string) (any, error) {
	return nil, errors.New("Redis has no schema to draw")
}

func (r *redisDB) Definition(context.Context, Target, string) (any, error) {
	return nil, errors.New("Redis keys have no definition")
}

// redisText shows bytes as text, or as 0x... when they are not valid text.
func redisText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return hexText([]byte(s))
}

// redisValue reverses redisText for a value that replaces old.
func redisValue(text, old string) string {
	if !utf8.ValidString(old) {
		return string(parseBinary(text))
	}
	return text
}

// describe returns grid rows for the given keys, in three round trips at most.
func (r *redisDB) describe(ctx context.Context, c redis.UniversalClient, keys []string, limit int) ([][]any, error) {
	rows := [][]any{}
	if len(keys) == 0 {
		return rows, nil
	}
	types, ttls := make([]*redis.StatusCmd, len(keys)), make([]*redis.DurationCmd, len(keys))
	if _, err := c.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, k := range keys {
			types[i], ttls[i] = p.Type(ctx, k), p.PTTL(ctx, k)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	sizes, values := make([]*redis.IntCmd, len(keys)), make([]*redis.StringCmd, len(keys))
	end := int64(-1)
	if limit > 0 {
		end = int64(limit)
	}
	// Errors are per key: one may have expired or changed type since.
	c.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, k := range keys {
			switch types[i].Val() {
			case "string":
				sizes[i], values[i] = p.StrLen(ctx, k), p.GetRange(ctx, k, 0, end)
			case "hash":
				sizes[i] = p.HLen(ctx, k)
			case "list":
				sizes[i] = p.LLen(ctx, k)
			case "set":
				sizes[i] = p.SCard(ctx, k)
			case "zset":
				sizes[i] = p.ZCard(ctx, k)
			case "stream":
				sizes[i] = p.XLen(ctx, k)
			}
		}
		return nil
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for i, k := range keys {
		typ := types[i].Val()
		if typ == "none" {
			continue
		}
		var ttl, size, value any
		if d := ttls[i].Val(); d > 0 {
			ttl = strconv.FormatInt(int64((d+time.Second-1)/time.Second), 10)
		}
		if sizes[i] != nil && sizes[i].Err() == nil {
			size = strconv.FormatInt(sizes[i].Val(), 10)
		}
		if values[i] != nil && values[i].Err() == nil {
			b, n := values[i].Val(), sizes[i].Val()
			if limit > 0 && n > int64(limit) {
				// Cutting may split a character, so judge the text without its end.
				if head := strings.ToValidUTF8(b, ""); len(b)-len(head) < utf8.UTFMax {
					value = clipped([]byte(head), limit, n)
				} else {
					value = clipped([]byte(hexText([]byte(b))), limit, n)
				}
			} else {
				value = redisText(b)
			}
		}
		rows = append(rows, []any{redisText(k), typ, ttl, size, value})
	}
	return rows, nil
}

func redisColumns(fields []Field) (out []Column) {
	for _, f := range fields {
		out = append(out, Column{f.Name, f.Type})
	}
	return
}

func (r *redisDB) Rows(ctx context.Context, t Target, q RowQuery) (*Page, error) {
	c := r.reader(t.DB)
	page := &Page{Offset: q.Offset, Limit: q.Limit}
	if t.Kind == "key" {
		typ, err := r.keyType(ctx, c, t.Table)
		if err != nil {
			return nil, err
		}
		page.Columns, page.PK = redisColumns(redisElements[typ].fields), redisElements[typ].pk
		rows, total, complete, err := r.elements(ctx, c, t.Table, typ, q)
		if err != nil {
			return nil, err
		}
		page.Rows = clipRows(rows)
		page.count(total, complete)
		if !complete {
			page.Note = "Large key: only part of it was searched."
		}
		return page, nil
	}
	keys, complete, err := r.keys(ctx, c, t.Table, q.Search, redisScanCap)
	if err != nil {
		return nil, err
	}
	total := int64(len(keys))
	keys = keys[min(q.Offset, len(keys)):min(q.Offset+q.Limit, len(keys))]
	if page.Rows, err = r.describe(ctx, c, keys, cellLimit); err != nil {
		return nil, err
	}
	page.Columns, page.PK = redisColumns(redisKeyFields), []string{"key"}
	page.Links = map[string]string{"key": "key"}
	page.count(total, true)
	if !complete {
		page.Note = fmt.Sprintf("Showing the first %d keys found. Search to narrow them down.", total)
	}
	return page, nil
}

func clipRows(rows [][]any) [][]any {
	for _, row := range rows {
		for i, v := range row {
			if s, ok := v.(string); ok {
				row[i] = clip([]byte(s), cellLimit)
			}
		}
	}
	return rows
}

// elements reads one page of a key's elements. Limit 0 means all of them.
func (r *redisDB) elements(ctx context.Context, c redis.UniversalClient, key, typ string, q RowQuery) (rows [][]any, total int64, complete bool, err error) {
	rows = [][]any{}
	from, to := int64(q.Offset), int64(q.Offset+q.Limit)-1
	limit := redisScanCap
	if q.Limit == 0 {
		to, limit = -1, 0
	}
	match := func(parts ...string) bool {
		return slices.ContainsFunc(parts, func(s string) bool {
			return strings.Contains(strings.ToLower(s), strings.ToLower(q.Search))
		})
	}
	// cut takes the page out of a complete list.
	cut := func(all [][]any, done bool) ([][]any, int64, bool, error) {
		n := len(all)
		if q.Limit > 0 {
			all = all[min(q.Offset, n):min(q.Offset+q.Limit, n)]
		}
		return all, int64(n), done, nil
	}
	switch typ {
	case "string":
		v, err := c.Get(ctx, key).Result()
		return [][]any{{redisText(key), redisText(v)}}, 1, true, err

	case "list":
		if q.Search == "" {
			values, err := c.LRange(ctx, key, from, to).Result()
			for i, v := range values {
				rows = append(rows, []any{strconv.FormatInt(from+int64(i), 10), redisText(v)})
			}
			return rows, c.LLen(ctx, key).Val(), true, err
		}
		values, err := c.LRange(ctx, key, 0, int64(limit)-1).Result()
		if err != nil {
			return nil, 0, false, err
		}
		for i, v := range values {
			if match(v) {
				rows = append(rows, []any{strconv.Itoa(i), redisText(v)})
			}
		}
		return cut(rows, limit == 0 || len(values) < limit)

	case "zset":
		if q.Search == "" {
			values, err := c.ZRangeWithScores(ctx, key, from, to).Result()
			for _, z := range values {
				rows = append(rows, []any{redisText(z.Member.(string)), strconv.FormatFloat(z.Score, 'g', -1, 64)})
			}
			return rows, c.ZCard(ctx, key).Val(), true, err
		}
		fallthrough

	case "hash":
		values := map[string]string{}
		names, done, err := scan(ctx, limit, func(cur uint64) ([]string, uint64, error) {
			cmd := c.HScan
			if typ == "zset" {
				cmd = c.ZScan
			}
			pairs, cur, err := cmd(ctx, key, cur, "", 1000).Result()
			var names []string
			for i := 0; i+1 < len(pairs); i += 2 {
				values[pairs[i]] = pairs[i+1]
				names = append(names, pairs[i])
			}
			return names, cur, err
		}, func(name string) bool { return match(name, values[name]) })
		if err != nil {
			return nil, 0, false, err
		}
		slices.Sort(names)
		for _, n := range names {
			rows = append(rows, []any{redisText(n), redisText(values[n])})
		}
		return cut(rows, done)

	case "set":
		names, done, err := scan(ctx, limit, func(cur uint64) ([]string, uint64, error) {
			return c.SScan(ctx, key, cur, "", 1000).Result()
		}, func(name string) bool { return match(name) })
		if err != nil {
			return nil, 0, false, err
		}
		slices.Sort(names)
		for _, n := range names {
			rows = append(rows, []any{redisText(n)})
		}
		return cut(rows, done)

	case "stream":
		// Streams have no offsets, so the entries before the page are read too.
		var entries []redis.XMessage
		if limit > 0 {
			entries, err = c.XRangeN(ctx, key, "-", "+", int64(limit)).Result()
		} else {
			entries, err = c.XRange(ctx, key, "-", "+").Result()
		}
		if err != nil {
			return nil, 0, false, err
		}
		for _, e := range entries {
			fields, _ := json.Marshal(e.Values)
			if match(e.ID, string(fields)) {
				rows = append(rows, []any{e.ID, string(fields)})
			}
		}
		return cut(rows, limit == 0 || len(entries) < limit)
	}
	return nil, 0, false, fmt.Errorf("unsupported type %s", typ)
}

func (r *redisDB) Row(ctx context.Context, t Target, key map[string]*string) (*Result, error) {
	c := r.reader(t.DB)
	name := t.Table
	if t.Kind != "key" {
		if key["key"] == nil {
			return nil, errNoKey
		}
		rows, err := r.describe(ctx, c, []string{*key["key"]}, 0)
		if err == nil && len(rows) == 0 {
			err = errors.New("this key no longer exists")
		}
		return &Result{Columns: redisColumns(redisKeyFields), Rows: rows}, err
	}
	typ, err := r.keyType(ctx, c, name)
	if err != nil {
		return nil, err
	}
	res := &Result{Columns: redisColumns(redisElements[typ].fields)}
	switch typ {
	case "string":
		res.Rows, _, _, err = r.elements(ctx, c, name, typ, RowQuery{})
	case "hash":
		if key["field"] == nil {
			return nil, errNoKey
		}
		var v string
		v, err = c.HGet(ctx, name, *key["field"]).Result()
		res.Rows = [][]any{{*key["field"], redisText(v)}}
	default:
		err = errors.New("this value is too long to edit here; use the Commands tab")
	}
	return res, err
}

func (r *redisDB) Export(ctx context.Context, t Target, q RowQuery, out *download) error {
	c := r.reader(t.DB)
	names := func(fields []Field) (n []string) {
		for _, f := range fields {
			n = append(n, f.Name)
		}
		return
	}
	if t.Kind == "key" {
		typ, err := r.keyType(ctx, c, t.Table)
		if err != nil {
			return err
		}
		rows, _, _, err := r.elements(ctx, c, t.Table, typ, RowQuery{Search: q.Search})
		if err != nil {
			return err
		}
		out.begin(names(redisElements[typ].fields))
		for _, row := range rows {
			if err := out.row(row); err != nil {
				return err
			}
		}
		return nil
	}
	keys, _, err := r.keys(ctx, c, t.Table, q.Search, 0)
	if err != nil {
		return err
	}
	out.begin(names(redisKeyFields))
	for chunk := range slices.Chunk(keys, 200) {
		rows, err := r.describe(ctx, c, chunk, 0)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := out.row(row); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------- editing ----------

// Change checks every edit while watching the keys, then sends them all in one
// MULTI. If a key changes in between, Redis runs none of them. In a cluster a
// MULTI covers only one hash slot, so there is one for each slot involved.
func (r *redisDB) Change(ctx context.Context, t Target, changes []rowChange) error {
	c := r.writer(t.DB)
	batches := [][]int{{}} // positions of the changes sent together
	bySlot := map[int64]int{}
	for i, ch := range changes {
		if r.cluster == nil || t.Kind == "key" {
			batches[0] = append(batches[0], i)
			continue
		}
		slot, err := c.ClusterKeySlot(ctx, redisKeyOf(ch)).Result()
		if err != nil {
			return fmt.Errorf("nothing was saved: %w", err)
		}
		n, ok := bySlot[slot]
		if !ok {
			n = len(bySlot)
			bySlot[slot] = n
			if n > 0 {
				batches = append(batches, nil)
			}
		}
		batches[n] = append(batches[n], i)
	}
	if len(batches) > 1 { // check them all before saving the first
		for _, batch := range batches {
			if err := r.changeSlot(ctx, c, t, changes, batch, false); err != nil {
				return fmt.Errorf("nothing was saved: %w", err)
			}
		}
	}
	var saved []int
	for _, batch := range batches {
		if err := r.changeSlot(ctx, c, t, changes, batch, true); err != nil {
			if len(saved) > 0 {
				return &partialError{applied: saved, err: err}
			}
			return fmt.Errorf("nothing was saved: %w", err)
		}
		saved = append(saved, batch...)
	}
	return nil
}

func redisKeyOf(c rowChange) string {
	for _, m := range []map[string]*string{c.Key, c.Values} {
		if m["key"] != nil {
			return *m["key"]
		}
	}
	return ""
}

// changeSlot checks the chosen changes and, with save, applies them together.
func (r *redisDB) changeSlot(ctx context.Context, c redis.UniversalClient, t Target, all []rowChange, chosen []int, save bool) error {
	var changes []rowChange
	var watch []string
	for _, i := range chosen {
		changes = append(changes, all[i])
		watch = append(watch, redisKeyOf(all[i]))
	}
	if t.Kind == "key" {
		watch = []string{t.Table}
	}
	if len(watch) == 0 {
		return nil
	}
	err := c.Watch(ctx, func(tx *redis.Tx) error {
		var steps []func(redis.Pipeliner)
		var err error
		if t.Kind == "key" {
			steps, err = r.elementEdits(ctx, tx, t.Table, changes)
		} else {
			steps, err = r.keyEdits(ctx, tx, changes)
		}
		if err != nil || !save {
			return err
		}
		_, err = tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
			for _, step := range steps {
				step(p)
			}
			return nil
		})
		return err
	}, watch...)
	if errors.Is(err, redis.TxFailedErr) {
		return errors.New("the data changed while saving. Reload and try again")
	}
	return err
}

func parseTTL(v *string) (time.Duration, error) {
	n, err := strconv.ParseInt(*v, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("ttl %q must be a number of seconds above 0, or NULL to never expire", *v)
	}
	return time.Duration(n) * time.Second, nil
}

func (r *redisDB) keyEdits(ctx context.Context, tx *redis.Tx, changes []rowChange) (steps []func(redis.Pipeliner), err error) {
	add := func(f func(redis.Pipeliner)) { steps = append(steps, f) }
	added := map[string]bool{}
	for _, ch := range changes {
		value, hasValue := ch.Values["value"]
		ttl, hasTTL := ch.Values["ttl"]
		var expire time.Duration
		if ttl != nil {
			if expire, err = parseTTL(ttl); err != nil {
				return nil, err
			}
		}
		if ch.Action == "insert" {
			if ch.Values["key"] == nil || *ch.Values["key"] == "" || value == nil {
				return nil, errors.New("a new record needs a key and a value; to create a hash, list or set, use the Commands tab")
			}
			key, text := *ch.Values["key"], *value
			if n, err := tx.Exists(ctx, key).Result(); err != nil {
				return nil, err
			} else if n > 0 || added[key] {
				return nil, fmt.Errorf("the key %q already exists", key)
			}
			added[key] = true
			add(func(p redis.Pipeliner) { p.Set(ctx, key, text, expire) })
			continue
		}
		if ch.Key["key"] == nil {
			return nil, errNoKey
		}
		key := *ch.Key["key"]
		typ, err := tx.Type(ctx, key).Result()
		if err != nil {
			return nil, err
		}
		if typ == "none" {
			return nil, fmt.Errorf("the key %q no longer exists", key)
		}
		switch ch.Action {
		case "delete":
			add(func(p redis.Pipeliner) { p.Del(ctx, key) })
		case "update":
			if hasValue {
				if typ != "string" {
					return nil, fmt.Errorf("%q is a %s: click the key to edit its elements", key, typ)
				}
				if value == nil {
					return nil, errors.New("a Redis value cannot be NULL; delete the key instead")
				}
				old, err := tx.Get(ctx, key).Result()
				if err != nil {
					return nil, err
				}
				text := redisValue(*value, old)
				add(func(p redis.Pipeliner) { p.Set(ctx, key, text, redis.KeepTTL) })
			}
			if hasTTL && ttl == nil {
				add(func(p redis.Pipeliner) { p.Persist(ctx, key) })
			} else if hasTTL {
				add(func(p redis.Pipeliner) { p.Expire(ctx, key, expire) })
			}
		default:
			return nil, errors.New("unknown action")
		}
	}
	return steps, nil
}

func (r *redisDB) elementEdits(ctx context.Context, tx *redis.Tx, key string, changes []rowChange) (steps []func(redis.Pipeliner), err error) {
	add := func(f func(redis.Pipeliner)) { steps = append(steps, f) }
	typ, err := r.keyType(ctx, tx, key)
	if err != nil {
		return nil, err
	}
	def := redisElements[typ]
	tomb := "" // marks list elements to remove: LREM works by value, not position
	for _, ch := range changes {
		get := func(m map[string]*string, name string) string {
			if m[name] == nil {
				return ""
			}
			return *m[name]
		}
		if ch.Action != "insert" {
			for _, name := range def.pk {
				if ch.Key[name] == nil {
					return nil, errNoKey
				}
			}
		} else if typ != "stream" {
			for _, f := range def.fields {
				if f.NotNull && !f.Generated && ch.Values[f.Name] == nil {
					return nil, fmt.Errorf("%s is required", f.Name)
				}
			}
		}
		for name, v := range ch.Values {
			if v == nil && !(typ == "stream" && name == "id") {
				return nil, fmt.Errorf("%s cannot be NULL in Redis", name)
			}
		}
		value, id := get(ch.Values, "value"), get(ch.Key, def.pk[0])

		switch typ + " " + ch.Action {
		case "string update":
			old, err := tx.Get(ctx, key).Result()
			if err != nil {
				return nil, err
			}
			text := redisValue(value, old)
			add(func(p redis.Pipeliner) { p.Set(ctx, key, text, redis.KeepTTL) })
		case "string delete":
			add(func(p redis.Pipeliner) { p.Del(ctx, key) })

		case "hash insert":
			field := get(ch.Values, "field")
			if exists, err := tx.HExists(ctx, key, field).Result(); err != nil {
				return nil, err
			} else if exists {
				return nil, fmt.Errorf("the field %q already exists", field)
			}
			add(func(p redis.Pipeliner) { p.HSet(ctx, key, field, value) })
		case "hash update", "hash delete":
			old, err := tx.HGet(ctx, key, id).Result()
			if err != nil {
				return nil, fmt.Errorf("the field %q no longer exists", id)
			}
			if ch.Action == "delete" {
				add(func(p redis.Pipeliner) { p.HDel(ctx, key, id) })
			} else {
				text := redisValue(value, old)
				add(func(p redis.Pipeliner) { p.HSet(ctx, key, id, text) })
			}

		case "list insert":
			add(func(p redis.Pipeliner) { p.RPush(ctx, key, value) })
		case "list update", "list delete":
			index, err := strconv.ParseInt(id, 10, 64)
			if err != nil {
				return nil, err
			}
			old, err := tx.LIndex(ctx, key, index).Result()
			if err != nil || redisText(old) != get(ch.Key, "value") {
				return nil, errors.New("the list has changed since it was loaded. Reload and try again")
			}
			text := redisValue(value, old)
			if ch.Action == "delete" {
				if tomb == "" {
					tomb = "pgpeek-deleted-" + rand.Text()
				}
				text = tomb
			}
			add(func(p redis.Pipeliner) { p.LSet(ctx, key, index, text) })

		case "set insert", "set update", "set delete":
			member := get(ch.Values, "member")
			if ch.Action != "delete" {
				if exists, err := tx.SIsMember(ctx, key, member).Result(); err != nil {
					return nil, err
				} else if exists {
					return nil, fmt.Errorf("%q is already in the set", member)
				}
			}
			if ch.Action != "insert" {
				if exists, err := tx.SIsMember(ctx, key, id).Result(); err != nil {
					return nil, err
				} else if !exists {
					return nil, fmt.Errorf("%q is no longer in the set", id)
				}
				add(func(p redis.Pipeliner) { p.SRem(ctx, key, id) })
			}
			if ch.Action != "delete" {
				add(func(p redis.Pipeliner) { p.SAdd(ctx, key, member) })
			}

		case "zset insert", "zset update":
			score, err := strconv.ParseFloat(get(ch.Values, "score"), 64)
			if err != nil {
				return nil, fmt.Errorf("score %q is not a number", get(ch.Values, "score"))
			}
			member := id
			if ch.Action == "insert" {
				member = get(ch.Values, "member")
			}
			_, err = tx.ZScore(ctx, key, member).Result()
			if ch.Action == "insert" && err == nil {
				return nil, fmt.Errorf("%q is already in the sorted set", member)
			} else if ch.Action == "update" && err != nil {
				return nil, fmt.Errorf("%q is no longer in the sorted set", member)
			}
			add(func(p redis.Pipeliner) { p.ZAdd(ctx, key, redis.Z{Score: score, Member: member}) })
		case "zset delete":
			if err := tx.ZScore(ctx, key, id).Err(); err != nil {
				return nil, fmt.Errorf("%q is no longer in the sorted set", id)
			}
			add(func(p redis.Pipeliner) { p.ZRem(ctx, key, id) })

		case "stream insert":
			var fields map[string]any
			if err := json.Unmarshal([]byte(get(ch.Values, "fields")), &fields); err != nil || len(fields) == 0 {
				return nil, errors.New(`fields must be a JSON object such as {"name": "value"}`)
			}
			for k, v := range fields {
				if _, ok := v.(string); !ok {
					b, _ := json.Marshal(v)
					fields[k] = string(b)
				}
			}
			entry := &redis.XAddArgs{Stream: key, ID: get(ch.Values, "id"), Values: fields}
			add(func(p redis.Pipeliner) { p.XAdd(ctx, entry) })
		case "stream delete":
			add(func(p redis.Pipeliner) { p.XDel(ctx, key, id) })

		default:
			return nil, fmt.Errorf("a %s cannot be changed with %s", typ, ch.Action)
		}
	}
	if tomb != "" {
		// After the edits by position, before Redis can show the marks: MULTI is atomic.
		add(func(p redis.Pipeliner) { p.LRem(ctx, key, 0, tomb) })
	}
	return steps, nil
}

// ---------- command editor ----------

// Commands that take over the connection or never answer.
var redisRefused = []string{"subscribe", "psubscribe", "ssubscribe", "monitor", "sync", "psync", "hello", "reset", "quit"}

// Commands that need one connection, or would silently cover only part of a cluster.
var redisOneNode = []string{"multi", "exec", "discard", "watch", "unwatch", "select", "scan", "keys", "randomkey", "flushall", "flushdb",
	"swapdb", "config", "script", "function", "acl", "client", "debug", "shutdown", "save", "bgsave", "bgrewriteaof",
	"slowlog", "latency", "module", "replicaof", "slaveof", "failover"}

type redisDoer interface {
	Do(ctx context.Context, args ...any) *redis.Cmd
}

// Harmless commands that Redis does not flag as read-only.
var redisHarmless = []string{"ping", "echo", "info", "time", "command", "lastsave", "select"}

func (r *redisDB) Query(ctx context.Context, db, text string, mode queryMode) (*Result, error) {
	var commands [][]any
	for line := range strings.Lines(text) {
		args, err := splitCommand(line)
		if err != nil {
			return nil, err
		}
		if len(args) > 0 {
			commands = append(commands, args)
		}
	}
	if len(commands) == 0 {
		return nil, errors.New("type a command, such as GET mykey")
	}
	var conn redisDoer
	if r.cluster != nil {
		conn = r.once // finds the node for each command
	} else {
		// A client of its own: SELECT, MULTI and the like must not leak out.
		opt := *r.client(db).Options()
		opt.PoolSize = 1
		client := redis.NewClient(&opt)
		defer client.Close()
		c := client.Conn()
		defer c.Close()
		conn = c
	}

	for _, args := range commands {
		name := strings.ToLower(args[0].(string))
		if slices.Contains(redisRefused, name) {
			return nil, fmt.Errorf("%s is not available here; use redis-cli", strings.ToUpper(name))
		}
		if !mode.Write && !slices.Contains(redisHarmless, name) {
			if ok, err := redisReadOnly(ctx, conn, args); err != nil {
				return nil, err
			} else if !ok {
				return nil, fmt.Errorf("read-only mode: %s is not a read command. Nothing was run", strings.ToUpper(name))
			}
		}
		if r.cluster != nil && slices.Contains(redisOneNode, name) {
			return nil, fmt.Errorf("%s works on a single node; connect to that node with redis-cli", strings.ToUpper(name))
		}
	}
	var reply any
	for _, args := range commands {
		var err error
		if r.cluster != nil && strings.EqualFold(args[0].(string), "dbsize") {
			if reply, err = r.cluster.DBSize(ctx).Result(); err != nil { // the sum of all nodes
				return nil, err
			}
			continue
		}
		if reply, err = conn.Do(ctx, args...).Result(); err != nil && !errors.Is(err, redis.Nil) {
			return nil, fmt.Errorf("%v: %w", args[0], err)
		}
	}
	return redisReply(reply), nil
}

// redisReadOnly asks the server whether a command (or subcommand) only reads.
func redisReadOnly(ctx context.Context, conn redisDoer, args []any) (bool, error) {
	names := []any{args[0]}
	if len(args) > 1 {
		names = append(names, fmt.Sprintf("%v|%v", args[0], args[1])) // Redis 7: "object|encoding"
	}
	for _, name := range names {
		reply, err := conn.Do(ctx, "command", "info", name).Slice()
		if err != nil && !errors.Is(err, redis.Nil) {
			return false, err
		}
		if len(reply) == 0 {
			continue
		}
		if info, ok := reply[0].([]any); ok && len(info) > 2 {
			flags, _ := info[2].([]any)
			for _, f := range flags {
				if f == "readonly" {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

func redisReply(reply any) *Result {
	res := &Result{Columns: []Column{{"reply", ""}}, Rows: [][]any{}, Command: "OK"}
	items, ok := reply.([]any)
	if !ok {
		if reply != nil {
			reply = clip([]byte(redisPlain(reply)), cellLimit*100)
		}
		res.Rows = append(res.Rows, []any{reply})
		return res
	}
	res.Columns = []Column{{"#", "integer"}, {"value", ""}}
	res.Command = fmt.Sprintf("%d items", len(items))
	for i, v := range items {
		if i == sqlCap {
			res.Truncated = true
			break
		}
		var cell any
		if v != nil {
			cell = clip([]byte(redisPlain(v)), cellLimit*10)
		}
		res.Rows = append(res.Rows, []any{strconv.Itoa(i + 1), cell})
	}
	return res
}

func redisPlain(v any) string {
	switch v := v.(type) {
	case string:
		return redisText(v)
	case []any:
		b, _ := json.Marshal(v)
		return string(b)
	default:
		return fmt.Sprint(v)
	}
}

// splitCommand splits a line the way redis-cli does.
func splitCommand(line string) ([]any, error) {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "#") {
		return nil, nil
	}
	var args []any
	for i := 0; i < len(line); {
		if line[i] == ' ' || line[i] == '\t' {
			i++
			continue
		}
		var b strings.Builder
		quote := byte(0)
		if line[i] == '"' || line[i] == '\'' {
			quote = line[i]
			i++
		}
		closed := quote == 0
		for ; i < len(line); i++ {
			c := line[i]
			if quote == 0 && (c == ' ' || c == '\t') {
				break
			}
			if quote != 0 && c == quote {
				closed = true
				i++
				break
			}
			if c == '\\' && quote != 0 && i+1 < len(line) {
				next := line[i+1]
				if quote == '\'' {
					if next == '\'' {
						c = next
						i++
					}
				} else if n, err := strconv.ParseUint(line[min(i+2, len(line)):min(i+4, len(line))], 16, 8); next == 'x' && err == nil && i+4 <= len(line) {
					c = byte(n)
					i += 3
				} else {
					c = next
					if at := strings.IndexByte("nrtba", next); at >= 0 {
						c = "\n\r\t\b\a"[at]
					}
					i++
				}
			}
			b.WriteByte(c)
		}
		if !closed {
			return nil, errors.New("a quoted argument is not closed")
		}
		if quote != 0 && i < len(line) && line[i] != ' ' && line[i] != '\t' {
			return nil, errors.New("a closing quote must be followed by a space")
		}
		args = append(args, b.String())
	}
	return args, nil
}
