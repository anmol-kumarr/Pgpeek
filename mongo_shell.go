package main

// Reads the part of the mongosh language people use every day: JSON-like
// values and db.collection.method(...) calls. Calls become server commands.

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type shell struct {
	s string
	i int
}

func (p *shell) fail(what string) error {
	near := p.s[min(p.i, len(p.s)):min(p.i+20, len(p.s))]
	if near == "" {
		return fmt.Errorf("%s at the end", what)
	}
	return fmt.Errorf("%s near %q", what, near)
}

// space skips blanks and comments.
func (p *shell) space() {
	for p.i < len(p.s) {
		switch {
		case strings.IndexByte(" \t\r\n", p.s[p.i]) >= 0:
			p.i++
		case strings.HasPrefix(p.s[p.i:], "//"):
			if n := strings.IndexByte(p.s[p.i:], '\n'); n >= 0 {
				p.i += n
			} else {
				p.i = len(p.s)
			}
		case strings.HasPrefix(p.s[p.i:], "/*"):
			if n := strings.Index(p.s[p.i:], "*/"); n >= 0 {
				p.i += n + 2
			} else {
				p.i = len(p.s)
			}
		default:
			return
		}
	}
}

func (p *shell) take(tok string) bool {
	p.space()
	if strings.HasPrefix(p.s[p.i:], tok) {
		p.i += len(tok)
		return true
	}
	return false
}

func (p *shell) peek() byte {
	p.space()
	if p.i < len(p.s) {
		return p.s[p.i]
	}
	return 0
}

func (p *shell) word() string {
	p.space()
	start := p.i
	for p.i < len(p.s) {
		c := p.s[p.i]
		if c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80 {
			p.i++
		} else {
			break
		}
	}
	return p.s[start:p.i]
}

func (p *shell) str() (string, error) {
	quote := p.s[p.i]
	p.i++
	var b strings.Builder
	for p.i < len(p.s) {
		c := p.s[p.i]
		p.i++
		switch c {
		case quote:
			return b.String(), nil
		case '\\':
			if p.i >= len(p.s) {
				return "", p.fail("unfinished string")
			}
			e := p.s[p.i]
			p.i++
			switch e {
			case 'u':
				hex := p.s[p.i:min(p.i+4, len(p.s))]
				// Let the JSON rules handle it, including surrogate pairs.
				if strings.HasPrefix(p.s[min(p.i+4, len(p.s)):], `\u`) {
					hex = p.s[p.i:min(p.i+10, len(p.s))]
				}
				out, err := strconv.Unquote(`"\u` + hex[:min(4, len(hex))] + `"`)
				if len(hex) == 10 {
					hi, _ := strconv.ParseUint(hex[:4], 16, 32)
					lo, _ := strconv.ParseUint(hex[6:], 16, 32)
					if hi >= 0xD800 && hi < 0xDC00 && lo >= 0xDC00 && lo < 0xE000 {
						out, err = string(rune((hi-0xD800)<<10|(lo-0xDC00)+0x10000)), nil
						p.i += 6
					}
				}
				if err != nil {
					return "", p.fail("bad \\u escape")
				}
				b.WriteString(out)
				p.i += 4
			case 'n', 't', 'r', 'b', 'f':
				b.WriteByte("\n\t\r\b\f"[strings.IndexByte("ntrbf", e)])
			default:
				b.WriteByte(e)
			}
		default:
			b.WriteByte(c)
		}
	}
	return "", p.fail("unfinished string")
}

func (p *shell) value() (any, error) {
	c := p.peek()
	switch {
	case c == '{':
		return p.object()
	case c == '[':
		p.i++
		out := bson.A{}
		for !p.take("]") {
			v, err := p.value()
			if err != nil {
				return nil, err
			}
			out = append(out, v)
			if !p.take(",") && p.peek() != ']' {
				return nil, p.fail("expected , or ]")
			}
		}
		return out, nil
	case c == '"' || c == '\'' || c == '`':
		return p.str()
	case c == '/':
		return p.regex()
	case c == '-' || c == '+' || c == '.' || c >= '0' && c <= '9':
		start := p.i
		for p.i < len(p.s) && strings.IndexByte("+-.eE0123456789", p.s[p.i]) >= 0 {
			p.i++
		}
		return number(p.s[start:p.i])
	}
	name := p.word()
	switch name {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "null", "undefined":
		return nil, nil
	case "new":
		name = p.word()
	case "":
		return nil, p.fail("expected a value")
	}
	if !p.take("(") {
		return nil, fmt.Errorf("unknown word %q: put text in quotes", name)
	}
	args, err := p.args()
	if err != nil {
		return nil, err
	}
	text := ""
	if len(args) > 0 {
		text = fmt.Sprint(args[0])
	}
	switch name {
	case "ObjectId":
		if len(args) == 0 {
			return bson.NewObjectID(), nil
		}
		return bson.ObjectIDFromHex(text)
	case "ISODate", "Date":
		if len(args) == 0 {
			return bson.NewDateTimeFromTime(time.Now()), nil
		}
		if n, ok := toInt(args[0]); ok {
			return bson.DateTime(n), nil
		}
		return parseDate(text)
	case "NumberInt", "Int32":
		n, err := strconv.ParseInt(text, 10, 32)
		return int32(n), err
	case "NumberLong", "Long":
		return strconv.ParseInt(text, 10, 64)
	case "NumberDecimal", "Decimal128":
		return bson.ParseDecimal128(text)
	case "Double":
		return strconv.ParseFloat(text, 64)
	case "UUID":
		return parseUUID(text)
	}
	return nil, fmt.Errorf("%s(...) is not supported here", name)
}

func number(s string) (any, error) {
	if n, err := strconv.ParseInt(s, 10, 32); err == nil {
		return int32(n), nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil, fmt.Errorf("%q is not a number", s)
	}
	return f, nil
}

func (p *shell) regex() (any, error) {
	p.i++
	start, class := p.i, false
	for ; p.i < len(p.s) && (p.s[p.i] != '/' || class); p.i++ {
		switch p.s[p.i] {
		case '\\':
			p.i++
		case '[':
			class = true
		case ']':
			class = false
		}
	}
	if p.i >= len(p.s) {
		return nil, p.fail("unfinished regular expression")
	}
	pattern := p.s[start:p.i]
	p.i++
	return bson.Regex{Pattern: pattern, Options: p.word()}, nil
}

// Keys that mark a typed value in Extended JSON, such as {"$oid": "..."}.
var extended = map[string]bool{
	"$oid": true, "$date": true, "$numberInt": true, "$numberLong": true, "$numberDouble": true, "$numberDecimal": true,
	"$binary": true, "$uuid": true, "$timestamp": true, "$regularExpression": true, "$minKey": true, "$maxKey": true,
	"$symbol": true, "$code": true,
}

func (p *shell) object() (any, error) {
	p.i++
	out := bson.D{}
	for !p.take("}") {
		var key string
		var err error
		if c := p.peek(); c == '"' || c == '\'' || c == '`' {
			key, err = p.str()
		} else if key = p.word(); key == "" {
			err = p.fail("expected a field name")
		}
		if err != nil {
			return nil, err
		}
		if !p.take(":") {
			return nil, p.fail("expected :")
		}
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		out = append(out, bson.E{Key: key, Value: v})
		if !p.take(",") && p.peek() != '}' {
			return nil, p.fail("expected , or }")
		}
	}
	if len(out) > 0 && extended[out[0].Key] {
		b, err := bson.MarshalExtJSON(bson.D{{Key: "v", Value: out}}, false, false)
		if err != nil {
			return nil, err
		}
		var wrapped bson.D
		if err := bson.UnmarshalExtJSON(b, false, &wrapped); err != nil {
			return nil, err
		}
		return wrapped[0].Value, nil
	}
	return out, nil
}

// args reads call arguments up to the closing parenthesis.
func (p *shell) args() ([]any, error) {
	var out []any
	for !p.take(")") {
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		if !p.take(",") && p.peek() != ')' {
			return nil, p.fail("expected , or )")
		}
	}
	return out, nil
}

// parseValue reads one complete value.
func parseValue(s string) (any, error) {
	p := &shell{s: s}
	v, err := p.value()
	if err == nil && p.peek() != 0 {
		err = p.fail("unexpected text")
	}
	return v, err
}

func toInt(v any) (int64, bool) {
	switch v := v.(type) {
	case int32:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		return int64(v), v == float64(int64(v))
	}
	return 0, false
}

func parseDate(s string) (bson.DateTime, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return bson.NewDateTimeFromTime(t), nil
		}
	}
	return 0, fmt.Errorf("%q is not a date such as 2026-01-31T09:30:00Z", s)
}

// parseCommand turns editor text into a database command. verbosity is set by
// a trailing or leading .explain().
func parseCommand(text string) (cmd bson.D, admin bool, verbosity string, err error) {
	p := &shell{s: strings.TrimRight(strings.TrimSpace(text), "; \t\r\n")}
	if p.peek() == '{' {
		v, err := parseValue(p.s)
		if err != nil {
			return nil, false, "", err
		}
		cmd, ok := v.(bson.D)
		if !ok || len(cmd) == 0 {
			return nil, false, "", errors.New("expected a command such as {ping: 1}")
		}
		return cmd, false, "", nil
	}
	if p.word() != "db" {
		return nil, false, "", errors.New(`expected db.collection.find({...}) or a command such as {ping: 1}`)
	}
	// Everything up to the first call that is a method names the collection.
	coll := ""
	for {
		if p.take("[") {
			if c := p.peek(); c != '"' && c != '\'' {
				return nil, false, "", p.fail("expected a collection name in quotes")
			}
			name, err := p.str()
			if err != nil {
				return nil, false, "", err
			}
			coll = name
			if !p.take("]") {
				return nil, false, "", p.fail("expected ]")
			}
			continue
		}
		if !p.take(".") {
			return nil, false, "", p.fail("expected .method(...)")
		}
		name := p.word()
		if !p.take("(") {
			if coll != "" {
				name = coll + "." + name
			}
			coll = name
			continue
		}
		args, err := p.args()
		if err != nil {
			return nil, false, "", err
		}
		switch {
		case coll == "" && name == "getCollection" && len(args) == 1:
			coll = fmt.Sprint(args[0])
			continue
		case coll == "" && (name == "runCommand" || name == "adminCommand") && len(args) == 1:
			cmd, ok := args[0].(bson.D)
			if !ok || len(cmd) == 0 {
				return nil, false, "", errors.New("expected a command such as {ping: 1}")
			}
			return cmd, name == "adminCommand", "", nil
		case coll == "" && name == "getCollectionNames", coll == "" && name == "getCollectionInfos":
			return bson.D{{Key: "listCollections", Value: 1}}, false, "", nil
		case coll == "" && name == "stats":
			return bson.D{{Key: "dbStats", Value: 1}}, false, "", nil
		case coll == "":
			return nil, false, "", fmt.Errorf("db.%s() is not supported; run it as a command, such as {%s: 1}", name, name)
		case name == "explain":
			verbosity = "queryPlanner"
			if len(args) > 0 {
				verbosity = fmt.Sprint(args[0])
			}
			continue
		}
		if cmd, err = methodCommand(coll, name, args); err != nil {
			return nil, false, "", err
		}
		break
	}
	// Chained calls: .sort({...}).limit(5)
	for p.take(".") {
		name := p.word()
		if !p.take("(") {
			return nil, false, "", p.fail("expected (")
		}
		args, err := p.args()
		if err != nil {
			return nil, false, "", err
		}
		var arg any
		if len(args) > 0 {
			arg = args[0]
		}
		switch name {
		case "sort", "limit", "skip", "hint", "collation", "maxTimeMS", "comment", "projection", "min", "max", "batchSize", "allowDiskUse":
			if name == "allowDiskUse" && arg == nil {
				arg = true
			}
			cmd = append(cmd, bson.E{Key: name, Value: arg})
		case "toArray", "pretty", "next":
		case "count", "size":
			if cmd[0].Key != "find" {
				return nil, false, "", fmt.Errorf(".%s() is not supported here", name)
			}
			count := bson.D{{Key: "count", Value: cmd[0].Value}}
			for _, e := range cmd[1:] {
				if e.Key == "filter" {
					count = append(count, bson.E{Key: "query", Value: e.Value})
				} else if name == "size" && (e.Key == "limit" || e.Key == "skip") {
					count = append(count, e)
				}
			}
			cmd = count
		case "explain":
			verbosity = "queryPlanner"
			if arg != nil {
				verbosity = fmt.Sprint(arg)
			}
		default:
			return nil, false, "", fmt.Errorf(".%s() is not supported", name)
		}
	}
	if p.peek() != 0 {
		return nil, false, "", p.fail("one statement at a time: unexpected text")
	}
	return cmd, false, verbosity, nil
}

func methodCommand(coll, name string, args []any) (bson.D, error) {
	arg := func(i int) any {
		if i < len(args) && args[i] != nil {
			return args[i]
		}
		return bson.D{}
	}
	options := func(i int) bson.D { d, _ := arg(i).(bson.D); return d }
	need := func(n int) error {
		if len(args) < n {
			return fmt.Errorf("%s needs %d argument(s)", name, n)
		}
		return nil
	}
	cmd := func(key string, rest ...bson.E) bson.D { return append(bson.D{{Key: key, Value: coll}}, rest...) }

	switch name {
	case "find", "findOne":
		c := cmd("find", bson.E{Key: "filter", Value: arg(0)})
		if len(args) > 1 {
			c = append(c, bson.E{Key: "projection", Value: arg(1)})
		}
		if name == "findOne" {
			c = append(c, bson.E{Key: "limit", Value: 1})
		}
		return c, nil
	case "aggregate":
		pipeline, ok := arg(0).(bson.A)
		rest := bson.D{}
		if ok {
			rest = options(1)
		} else {
			pipeline = args // stages may be passed one by one
		}
		return append(cmd("aggregate", bson.E{Key: "pipeline", Value: pipeline}, bson.E{Key: "cursor", Value: bson.D{}}), rest...), nil
	case "countDocuments", "count":
		return cmd("count", bson.E{Key: "query", Value: arg(0)}), nil
	case "estimatedDocumentCount":
		return cmd("count"), nil
	case "distinct":
		return cmd("distinct", bson.E{Key: "key", Value: arg(0)}, bson.E{Key: "query", Value: arg(1)}), need(1)
	case "insertOne", "insertMany", "insert":
		docs, ok := arg(0).(bson.A)
		if !ok {
			docs = bson.A{arg(0)}
		}
		return append(cmd("insert", bson.E{Key: "documents", Value: docs}), options(1)...), need(1)
	case "updateOne", "updateMany", "replaceOne":
		if err := need(2); err != nil {
			return nil, err
		}
		if d, ok := arg(1).(bson.D); ok {
			operators := len(d) > 0 && strings.HasPrefix(d[0].Key, "$")
			if operators == (name == "replaceOne") {
				return nil, fmt.Errorf("%s: the second argument must %s", name,
					map[bool]string{true: "be a whole document", false: "use operators, such as {$set: {...}}"}[operators])
			}
		}
		u := bson.D{{Key: "q", Value: arg(0)}, {Key: "u", Value: arg(1)}, {Key: "multi", Value: name == "updateMany"}}
		return cmd("update", bson.E{Key: "updates", Value: bson.A{append(u, options(2)...)}}), nil
	case "deleteOne", "deleteMany":
		limit := 0
		if name == "deleteOne" {
			limit = 1
		}
		d := bson.D{{Key: "q", Value: arg(0)}, {Key: "limit", Value: limit}}
		// Require the filter: a bare deleteMany() would empty the collection.
		return cmd("delete", bson.E{Key: "deletes", Value: bson.A{append(d, options(1)...)}}), need(1)
	case "createIndex":
		keys, ok := arg(0).(bson.D)
		if !ok || len(keys) == 0 {
			return nil, errors.New("createIndex needs keys, such as {name: 1}")
		}
		index := append(bson.D{{Key: "key", Value: keys}}, options(1)...)
		named := false
		var parts []string
		for _, e := range index {
			named = named || e.Key == "name"
		}
		for _, e := range keys {
			parts = append(parts, fmt.Sprintf("%s_%v", e.Key, e.Value))
		}
		if !named {
			index = append(index, bson.E{Key: "name", Value: strings.Join(parts, "_")})
		}
		return cmd("createIndexes", bson.E{Key: "indexes", Value: bson.A{index}}), nil
	case "dropIndex":
		return cmd("dropIndexes", bson.E{Key: "index", Value: arg(0)}), need(1)
	case "getIndexes":
		return cmd("listIndexes"), nil
	case "stats":
		return cmd("collStats"), nil
	case "drop":
		return cmd("drop"), nil
	}
	return nil, fmt.Errorf("%s() is not supported; run it as a command, such as {%s: %q, ...}", name, name, coll)
}
