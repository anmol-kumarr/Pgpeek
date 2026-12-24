# pgpeek

Browse and edit your databases in your browser, running entirely on your own computer. Works with PostgreSQL (and Neon), MySQL, MariaDB, SQLite, Redis, MongoDB and Cassandra.

[Website and live demo](https://anmol-kumarr.github.io/Pgpeek/)

```
  ██████╗  ██████╗ ██████╗ ███████╗███████╗██╗  ██╗
  ██╔══██╗██╔════╝ ██╔══██╗██╔════╝██╔════╝██║ ██╔╝
  ██████╔╝██║  ███╗██████╔╝█████╗  █████╗  █████╔╝
  ██╔═══╝ ██║   ██║██╔═══╝ ██╔══╝  ██╔══╝  ██╔═██╗
  ██║     ╚██████╔╝██║     ███████╗███████╗██║  ██╗
  ╚═╝      ╚═════╝ ╚═╝     ╚══════╝╚══════╝╚═╝  ╚═╝
```

![The pgpeek table view with unsaved changes](docs/screenshot.png)

- One binary with the web UI inside. No Node, Docker or config file.
- Edit data in the grid and save all changes together.
- See how your tables connect, as a diagram drawn from the foreign keys.
- Save databases by name and open them with `pgpeek name`.
- Query editor, search, filters, CSV and JSON export.
- Your database URL and data stay on your machine; pgpeek talks only to your database.

## Install

macOS or Linux, one command (needs only `curl`):

```sh
curl -fsSL https://raw.githubusercontent.com/anmol-kumarr/Pgpeek/main/get.sh | sh
```

It downloads the latest release, verifies its checksum and installs `pgpeek` to `~/.local/bin`. On Windows, download the `.exe` from the [releases page](https://github.com/anmol-kumarr/Pgpeek/releases).

### Build from source

Needs [Go](https://go.dev/dl/) 1.27 or newer.

```sh
git clone https://github.com/anmol-kumarr/Pgpeek.git
cd Pgpeek
./install.sh
```

To install to another folder, set `PGPEEK_BIN=/some/dir`. To uninstall: `rm ~/.local/bin/pgpeek`

## Run

```sh
pgpeek
```

It asks which database you want to open. Choose with the arrow keys and press Enter:

```
? Which database do you want to open?
❯ PostgreSQL     Neon, Supabase, RDS
  MySQL          MariaDB
  SQLite         a file on this computer
  Redis          Valkey
  MongoDB        Atlas
  Cassandra      ScyllaDB
```

Then paste the connection URL, or answer a few questions (host, port, user, password, database). For SQLite, give the path of the file. You can also paste a URL straight into the menu. URLs and passwords are hidden, so they do not appear on screen or in your shell history. If connecting fails, pgpeek shows why and asks again, keeping your answers except the password.

Your browser then opens at <http://localhost:4321>.

While it runs, type `o` then Enter to reopen the browser, or `q` then Enter (or Ctrl+C) to quit.

### Save a database

Add `--save` and a name. Once the connection works, it is saved on your computer:

```sh
pgpeek 'postgresql://user:password@host/dbname' --save shop
pgpeek --save shop      # or answer the questions, then save

pgpeek shop             # open it again
pgpeek list             # see them all; arrow keys and Enter to open one
pgpeek --remove shop    # forget it
```

If the database refuses the login, pgpeek asks for the user and password again, and saves the new login once it works. A database saved with `--read-only` opens read-only; use `--read-only=false` to edit it once.

> Saved URLs are kept **with their password, unencrypted**, in a file only your user account can read: `~/Library/Application Support/pgpeek/connections.json` on macOS, `~/.config/pgpeek/connections.json` on Linux, `%AppData%\pgpeek\connections.json` on Windows.

### Other ways to give the URL

```sh
# As an argument. Keep the quotes, or the shell cuts the URL at "&".
# The password is saved in your shell history.
pgpeek 'postgresql://user:password@host/dbname?sslmode=require'

# As an environment variable
DATABASE_URL='mysql://...' pgpeek
```

For Neon, copy the connection string from your project's **Connect** dialog. Both direct and pooled (`-pooler`) hosts are accepted.

### Options

| Flag | Meaning | Default |
| --- | --- | --- |
| `--read-only` | block all changes | editing allowed |
| `--save name` | save this connection | not saved |
| `--remove name` | forget a saved connection | |
| `--port N` | local port; the next free one is used if busy | 4321 |
| `--no-open` | do not open the browser | opens |
| `--timeout 30s` | longest a statement may run | 30s |
| `--version` | print the version | |

> **Editing is on by default.** Use `--read-only` when you only want to look, especially at a production database.

```sh
pgpeek --read-only
```

## Databases

| Database | URL | Notes |
| --- | --- | --- |
| PostgreSQL, Neon | `postgresql://user:password@host/dbname` | `?sslmode=require` checks the certificate |
| MySQL, MariaDB | `mysql://user:password@host:3306/dbname` | `?tls=true` requires TLS and checks the certificate; `?tls-ca=file.pem` for a private CA; `?socket=/path` for a local socket |
| SQLite | `path/to/file.db` or `sqlite:file` | the file must exist |
| Redis, Valkey | `redis://user:password@host:6379/0` | `rediss://` for TLS; `?tls-ca=file.pem` for a private CA. For Redis Cluster, give any node |
| MongoDB | `mongodb://user:password@host/dbname` or `mongodb+srv://...` | any standard MongoDB URL |
| Cassandra, ScyllaDB | `cassandra://user:password@host1,host2:9042/keyspace` | `?tls=true`, `?tls-ca=file.pem`, `?dc=name`, `?consistency=ONE` |

Characters such as `@`, `/`, `?` and `#` in a password must be percent-encoded (`@` is `%40`).

### What differs

| | Search | Filters | Sort | Diagram | Saving several changes |
| --- | --- | --- | --- | --- | --- |
| PostgreSQL, SQLite | yes | yes | yes | yes | all or none |
| MySQL, MariaDB | yes | yes | yes | yes | all or none (InnoDB tables) |
| MongoDB | yes | yes | yes | no | all or none; see below for servers without a replica set |
| Redis | yes | no | no | no | all or none; in a cluster, per hash slot |
| Cassandra | no | yes, slow on large tables | no | no | all or none |

**MongoDB.** Columns are the fields found in a sample of documents. Edits keep each value's type. Use **Add JSON** and **Edit JSON** for whole documents. The Query tab reads mongosh style, such as `db.users.find({age: {$gt: 30}}).sort({name: 1})`, and any command, such as `{dbStats: 1}`; it does not run JavaScript.

A MongoDB server without a replica set has no transactions. If a save fails half way there, pgpeek takes back the changes it already made. Until it has, other users can see them. If one cannot be taken back, for example because the connection was lost, pgpeek says how many were saved and keeps the rest as unsaved.

**Redis.** Keys are grouped by the text before the first `:`. Click a key to see and edit the elements of a hash, list, set, sorted set or stream. Set `ttl` in seconds, or to NULL to never expire. The Commands tab takes one command per line.

**Cassandra.** Totals are not shown, because counting reads the whole table. Primary key columns cannot be changed after a row is added.

## Using the UI

The tabs and buttons you see depend on the database.

**Sidebar.** Pick a database, then a table, view, collection, key group, function or other object. **Search objects** filters the list, and the reload button beside it refreshes the list.

**Browse.** The table grid.

| To do this | Do this |
| --- | --- |
| Edit a cell | Double-click it, type, press Enter. Tab moves to the next cell, Esc cancels. |
| Set a value to NULL | Press **NULL** beside the editor |
| Add a row | **+ Add record**. Untouched cells get the column default. |
| Delete or copy rows | Tick them, then **Delete** or **Duplicate** |
| Apply changes | **Save N changes**, or **Discard** |
| Search every column | Type in **Search rows**, press Enter |
| Filter | **Filters**, add conditions (all must match), **Apply** |
| Sort | Click a column name |
| Hide columns | **Columns** |
| Follow a foreign key | Click the underlined value |

Nothing is written until you press **Save**. If one change fails, none are saved.

**Structure** shows columns, keys, indexes and constraints. **Info** shows size, activity and privileges.

**Schema overview and Diagram.** Click **Diagram & overview** under a schema to see how the tables connect ([try it](https://anmol-kumarr.github.io/Pgpeek/demo/#/shop.db/main///diagram)):

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/site/img/diagram-dark.webp">
  <img src="docs/site/img/diagram-light.webp" alt="Five tables joined by lines, with the connections of the orders table highlighted">
</picture>

Each line starts at a foreign key and ends at the table it points to. Point at a table to highlight its lines. Tables without a foreign key between them get no line. Drag tables by their title; double-click a title to open the table. With more than 25 tables you get a map instead: tables are sorted into groups by name. Click a group to see its tables, then a table to see what it points to and what uses it. **Esc** goes back up, and **Show every column** draws all tables at once.

**SQL** (CQL, Query or Commands). Run with ⌘↵ (Ctrl+↵ on Linux). If text is selected, only that runs. **Explain** and **Analyze** show the query plan where the database has one; History keeps your last 50 queries in this browser.

> What you run here is applied immediately, unless you started with `--read-only`.

**Export** downloads a table as CSV or JSON, respecting your current filters.

## Troubleshooting

| Problem | Fix |
| --- | --- |
| `command not found: pgpeek` | Add `export PATH="$HOME/.local/bin:$PATH"` to `~/.zshrc`, then open a new terminal |
| `zsh: no matches found` or a cut-off URL | Quote the URL, or run `pgpeek` alone and paste it |
| `The database refused the user or password` | Type the login again when asked, or copy the connection string again |
| Certificate error with `sslmode=require` | pgpeek verifies the certificate. For a self-signed server use `sslmode=prefer`, which does not verify it |
| Cannot edit or delete rows | The table or collection needs a primary key, and pgpeek must not be in `--read-only` |
| First connection to Neon is slow | A suspended Neon compute takes a moment to wake |

## Limits

- No SQL Server or Oracle.
- No forms for creating or altering tables; use the editor tab.
- No CSV import.
- No Neon platform features such as branches, monitoring or backups.

## More

[How it works](docs/HOW-IT-WORKS.md): architecture, performance choices and security.

## Contributing

Contributions are very welcome and appreciated. Bug reports, ideas, documentation fixes and pull requests all help. See [CONTRIBUTING.md](CONTRIBUTING.md) to get started.

## License

[MIT](LICENSE). Free to use, change and share.
