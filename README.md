# pgpeek

Browse and edit a PostgreSQL or Neon database in your browser, running entirely on your own computer.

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
- Edit data in the grid and save all changes in one transaction.
- Schema diagram, SQL editor, search, filters, CSV and JSON export.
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

Paste your database URL at the prompt and press Enter. The input is hidden, so the password does not appear on screen or in your shell history. Your browser opens at <http://localhost:4321>.

While it runs, type `o` then Enter to reopen the browser, or `q` then Enter (or Ctrl+C) to quit.

### Other ways to give the URL

```sh
# As an argument. Keep the quotes, or the shell cuts the URL at "&".
# The password is saved in your shell history.
pgpeek 'postgresql://user:password@host/dbname?sslmode=require'

# As an environment variable
DATABASE_URL='postgresql://...' pgpeek
```

For Neon, copy the connection string from your project's **Connect** dialog. Both direct and pooled (`-pooler`) hosts are accepted.

### Options

| Flag | Meaning | Default |
| --- | --- | --- |
| `--read-only` | block all changes | editing allowed |
| `--port N` | local port; the next free one is used if busy | 4321 |
| `--no-open` | do not open the browser | opens |
| `--timeout 30s` | longest a statement may run | 30s |
| `--version` | print the version | |

> **Editing is on by default.** Use `--read-only` when you only want to look, especially at a production database.

```sh
pgpeek --read-only
```

## Using the UI

**Sidebar.** Pick a database, then a schema, table, view, materialized view, sequence, function or type. **Search objects** filters the list, and the reload button beside it refreshes the list.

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

**Schema overview and Diagram.** Click **Diagram & overview** under a schema. Drag tables by their title; double-click a title to open the table.

**SQL.** Run with ⌘↵ (Ctrl+↵ on Linux). If text is selected, only that runs. **Explain** and **Analyze** show the query plan; History keeps your last 50 queries in this browser.

> SQL you run here is applied immediately, unless you started with `--read-only`.

**Export** downloads a table as CSV or JSON, respecting your current filters.

## Troubleshooting

| Problem | Fix |
| --- | --- |
| `command not found: pgpeek` | Add `export PATH="$HOME/.local/bin:$PATH"` to `~/.zshrc`, then open a new terminal |
| `zsh: no matches found` or a cut-off URL | Quote the URL, or run `pgpeek` alone and paste it |
| `password authentication failed` | Copy the connection string again |
| Certificate error with `sslmode=require` | pgpeek verifies the certificate. For a self-signed server use `sslmode=prefer`, which does not verify it |
| Cannot edit or delete rows | The table needs a primary key, and pgpeek must not be in `--read-only` |
| First connection to Neon is slow | A suspended Neon compute takes a moment to wake |

## Limits

- PostgreSQL only.
- No forms for creating or altering tables; use the SQL tab.
- No CSV import.
- No Neon platform features such as branches, monitoring or backups.

## More

[How it works](docs/HOW-IT-WORKS.md): architecture, performance choices and security.

## Contributing

Contributions are very welcome and appreciated. Bug reports, ideas, documentation fixes and pull requests all help. See [CONTRIBUTING.md](CONTRIBUTING.md) to get started.

## License

[MIT](LICENSE). Free to use, change and share.
