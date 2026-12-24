# How pgpeek works

```
 Browser  ──HTTP on 127.0.0.1──▶  pgpeek (Go)  ──TLS──▶  your database
 HTML, CSS, JS                    JSON API
```

pgpeek is one Go program. It serves a small web page and a JSON API, and the API talks to your database. The page is plain HTML, CSS and JavaScript with no framework, embedded in the binary at build time.

## Files

| File | What it does |
| --- | --- |
| `main.go` | flags, startup, local server, request guard |
| `prompt.go` | the questions asked at start: which database, and how to connect |
| `saved.go` | saved connections, and recognising a refused login |
| `ui.go` | terminal logo, spinner, status panel |
| `api.go` | API handlers, shared by every database |
| `engine.go` | the `Engine` interface, shared types, choosing an engine from the URL |
| `postgres.go`, `postgres_catalog.go` | PostgreSQL |
| `sqldb.go` | browsing and editing shared by MySQL and SQLite |
| `mysql.go`, `sqlite.go` | what differs between those two |
| `redis.go` | Redis |
| `mongo.go`, `mongo_shell.go` | MongoDB, and the mongosh-style query reader |
| `cassandra.go` | Cassandra |
| `engine_test.go` | tests of every engine through the API |
| `web/` | the user interface |
| `docs/*.html`, `docs/site/` | the website, plain HTML and CSS with no build step |
| `docs/demo/` | the demo: a copy of `web/`, with `server.js` answering in place of the program from SQLite in the page |

## Adding a database

Implement `Engine` in a new file and add its URL scheme to `openEngine` in `engine.go`. `Traits` tells the page which tabs, filters and buttons to show, so most databases need no JavaScript.

## API

| Route | Purpose |
| --- | --- |
| `GET /api/info` | server version, databases, mode |
| `GET /api/tree` | every schema and object in one database |
| `GET /api/sizes` | row counts and sizes, where they are slow to get (MongoDB) |
| `GET /api/rows` | one page of rows, with sort, search and filters |
| `GET /api/row` | one full row, for editing shortened values |
| `GET /api/structure` | columns, indexes, constraints, statistics |
| `GET /api/diagram` | tables and foreign keys of a schema |
| `GET /api/definition` | source of a view, function or type |
| `GET /api/export` | CSV or JSON download |
| `POST /api/change` | a batch of inserts, updates and deletes |
| `POST /api/query` | text from the editor |

## How editing works

1. Edits, new rows and deletions are held in the browser until you press **Save**.
2. pgpeek applies them together: deletes, then updates, then inserts. SQL databases use a transaction, MongoDB a transaction on replica sets, Redis `WATCH` and `MULTI`, Cassandra a logged batch.
3. Updates and deletes find the row by its primary key, and each must change exactly one row.
4. Any failure cancels the whole batch. Two cases have no such guarantee from the server:
   - MongoDB without a replica set has no transactions. pgpeek checks every change first; if a write still fails, it undoes the earlier ones, newest first, but never overwrites a document somebody else has changed since.
   - A Redis Cluster can only group keys of one hash slot. pgpeek checks all slots first, then saves slot by slot.

   If changes do remain saved after an error, pgpeek says how many and keeps only the others as unsaved.

Table and column names are quoted and checked against the database catalog. Values from the grid are sent as query parameters, never pasted into a query by pgpeek.

Saving does not detect that someone else changed the same cell after you loaded it: your value replaces theirs. Redis lists are the exception: elements have no lasting identity, so an edit is refused if the list has moved.

Binary values are shown as `0x...` when they are not text, and can be edited in that form.

## Performance

| Choice | Effect |
| --- | --- |
| Rows are fetched one page at a time (25 to 500) | large tables open quickly |
| Tables estimated over 100,000 rows show the estimate | no full `count(*)` on every page |
| Filtered counts stop at 100,000 | bounded counting |
| Values over 300 bytes are shortened in the grid | small responses |
| The sidebar tree takes one or a few queries | few round trips to a remote database |
| Redis is read with `SCAN`, never `KEYS`, and stops after 10,000 keys | does not block the server |
| Cassandra pages continue from where the last one ended | no re-reading when paging forwards |
| Table structure is cached in the browser | paging does not re-read it |
| At most 4 connections per database, closed after 1 idle minute (MongoDB: 6, after 3) | light on the server; Neon can suspend |
| MongoDB: independent requests are sent together, field names are sampled without their values and kept for a minute, traffic is compressed, and collection sizes load after the list | a remote server, such as Atlas, needs few round trips |
| MongoDB: a page waits at most 1 second for its filtered total | a slow count does not hold up the rows |
| No named prepared statements | works with pooled (PgBouncer) endpoints |
| Exports are streamed | memory use does not grow with table size |

The editor shows at most 1,000 rows. Paging in SQL databases and MongoDB skips rows, so very deep pages of very large tables get slower. Exports have no statement timeout.

## Security

**Local only.** The server listens on `127.0.0.1`. It rejects requests with another `Host` header (DNS rebinding) and API calls from other websites.

**No login.** While pgpeek runs, anyone who can open a connection to your computer's loopback address, such as another user account on it, can use it.

**Read-only mode.** With `--read-only`, grid changes are refused and the editor only reads:

| Database | How |
| --- | --- |
| PostgreSQL, MySQL | one statement at a time in a read-only transaction |
| SQLite | the file is opened read-only |
| Redis | only commands the server itself marks as read-only |
| MongoDB | only a fixed list of reading commands; `$out` and `$merge` are refused |
| Cassandra | only `SELECT`, `DESCRIBE` and `LIST` |

This protects against mistakes. It is not a permission system: a privileged role can still cause effects such as ending other sessions. For a hard guarantee, connect as a database role that only has `SELECT`.

**Analyze** runs the query read-only, so analysing a `DELETE` or `UPDATE` fails instead of changing data.

**TLS.** For PostgreSQL, `sslmode=require` is upgraded to `verify-full`, so the server certificate is checked. MySQL and Cassandra check it with `tls=true`, and Redis with `rediss://`; without it, MySQL uses TLS if offered but does not check, and Cassandra uses none. The password is not printed. The URL is written to disk only with `--save`: it is stored unencrypted, password included, in `pgpeek/connections.json` in your configuration folder, readable only by your user account. Editor history, which may contain data you typed, is kept in the browser's local storage.

## Build and develop

```sh
go vet ./...          # check
go test ./...         # SQLite always; others need a server, see engine_test.go
go run . --no-open    # run from source
./install.sh          # build and install
```

The UI is embedded, so rebuild after changing anything in `web/`. Then update the demo with `cp web/*.js web/style.css docs/demo/`; a test checks that they match.

The direct dependencies are one driver per database, all pure Go so that no C compiler is needed, and `golang.org/x/term` (hidden input).
