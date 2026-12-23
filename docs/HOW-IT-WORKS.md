# How pgpeek works

```
 Browser  ──HTTP on 127.0.0.1──▶  pgpeek (Go)  ──TLS──▶  PostgreSQL / Neon
 HTML, CSS, JS                    JSON API
```

pgpeek is one Go program. It serves a small web page and a JSON API, and the API runs SQL against your database. The page is plain HTML, CSS and JavaScript with no framework, embedded in the binary at build time.

## Files

| File | What it does |
| --- | --- |
| `main.go` | flags, startup, local server, request guard |
| `ui.go` | terminal logo, URL prompt, spinner, status panel |
| `db.go` | connection pools, transactions, result formatting |
| `catalog.go` | SQL that reads the database structure |
| `api.go` | API handlers: browse, edit, query, export |
| `web/` | the user interface |

## API

| Route | Purpose |
| --- | --- |
| `GET /api/info` | server version, databases, mode |
| `GET /api/tree` | every schema and object in one database |
| `GET /api/rows` | one page of rows, with sort, search and filters |
| `GET /api/row` | one full row, for editing shortened values |
| `GET /api/structure` | columns, indexes, constraints, statistics |
| `GET /api/diagram` | tables and foreign keys of a schema |
| `GET /api/definition` | source of a view, function or type |
| `GET /api/export` | CSV or JSON download |
| `POST /api/change` | a batch of inserts, updates and deletes |
| `POST /api/query` | SQL from the editor |

## How editing works

1. Edits, new rows and deletions are held in the browser until you press **Save**.
2. pgpeek applies them in one transaction: deletes, then updates, then inserts.
3. Updates and deletes find the row by its primary key, and each must change exactly one row.
4. Any failure rolls back the whole batch.

Table and column names are quoted and checked against the database catalog. Values from the grid are sent as query parameters, never pasted into SQL.

Saving does not detect that someone else changed the same cell after you loaded it: your value replaces theirs.

## Performance

| Choice | Effect |
| --- | --- |
| Rows are fetched one page at a time (25 to 500) | large tables open quickly |
| Tables estimated over 100,000 rows show the estimate | no full `count(*)` on every page |
| Filtered counts stop at 100,000 | bounded counting |
| Values over 300 bytes are shortened in the grid | small responses |
| The sidebar tree is one query | few round trips to a remote database |
| Table structure is cached in the browser | paging does not re-read it |
| At most 4 connections per database, closed after 1 idle minute | light on the server; Neon can suspend |
| No named prepared statements | works with pooled (PgBouncer) endpoints |
| Exports are streamed | memory use does not grow with table size |

The SQL tab shows at most 1,000 rows. Paging uses `OFFSET`, so very deep pages of very large tables get slower. Exports have no statement timeout.

## Security

**Local only.** The server listens on `127.0.0.1`. It rejects requests with another `Host` header (DNS rebinding) and API calls from other websites.

**No login.** While pgpeek runs, anyone who can open a connection to your computer's loopback address, such as another user account on it, can use it.

**Read-only mode.** With `--read-only`, grid changes are refused and SQL runs one statement at a time inside a read-only transaction. This protects against mistakes. It is not a permission system: a privileged role can still cause effects such as ending other sessions. For a hard guarantee, connect as a database role that only has `SELECT`.

**Analyze** runs the query in a read-only transaction, so analysing a `DELETE` or `UPDATE` fails instead of changing data.

**TLS.** `sslmode=require` is upgraded to `verify-full`, so the server certificate is checked. The URL is not written to disk, and the password is not printed. SQL history, which may contain data you typed, is kept in the browser's local storage.

## Build and develop

```sh
go vet ./...          # check
go run . --no-open    # run from source
./install.sh          # build and install
```

The UI is embedded, so rebuild after changing anything in `web/`.

The only direct dependencies are [pgx](https://github.com/jackc/pgx) (PostgreSQL driver) and `golang.org/x/term` (hidden input).
