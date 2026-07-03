# Queryer

A local web app to query DuckDB data shadow-log exports. Browse apps/tables,
run SQL, or ask questions in natural language (text-to-SQL). No authentication —
runs locally.

## Data layout

`DATA_DIR` contains one folder per application; each folder name becomes a DuckDB
schema. Inside an app folder, an **entity** is the set of CSV files matching
`<entity>-*` (e.g. `test_app/user_org-*.csv`). Entity names use underscores,
never hyphens; the first `-` separates the entity name from the timestamp.

At startup (and on reload) each entity is materialized into an in-memory **temporal
(SCD2) table** named without any suffix:

```sql
CREATE TABLE "<app>"."<entity>" AS
SELECT *,
       modified_at::TIMESTAMP AS start_at,
       COALESCE(LAG(modified_at::TIMESTAMP, 1) OVER (PARTITION BY "<entity>_id" ORDER BY modified_at::TIMESTAMP DESC),
                CAST('9999-12-31' AS TIMESTAMP)) AS end_at
FROM read_csv('<DATA_DIR>/<app>/<entity>-*', union_by_name=TRUE);
```

- **Current rows** = `WHERE now() BETWEEN start_at AND end_at`.
- The primary key column is assumed to be `<entity>_id` (convention).
- `modified_at` is assumed unique per key.

### Plain (non-temporal) tables

If an entity's CSV files have **no `modified_at` column**, it isn't a shadow
log — it's assumed to be a plain, continually-appended fact table and is
loaded as-is, with no SCD2 wrapping:

```sql
CREATE TABLE "<app>"."<entity>" AS
SELECT * FROM read_csv('<DATA_DIR>/<app>/<entity>-*', union_by_name=TRUE);
```

Such a table has no `start_at`/`end_at`/`modified_at`, no Current/All toggle,
and its table-list count is a plain row total rather than a current-row
count. Whether an entity is temporal or plain is detected automatically per
entity at materialization time — a `DATA_DIR`/app folder can freely mix both
kinds of table.

## Build prerequisites

`go-duckdb` v1.8.5 ships a **prebuilt `libduckdb`** per platform, so you do not need
`cmake` or to compile DuckDB from source. You only need the C++ standard library
on the link path (`libstdc++.so`), which the `g++` package provides:

```bash
sudo apt-get install g++
```

Then generate the templ templates and build:

```bash
go install github.com/a-h/templ/cmd/templ@latest
templ generate          # produces *_templ.go
go mod tidy
go build ./...
```

If you ever hit `ld: cannot find -lstdc++`, the unversioned `libstdc++.so` dev
symlink is missing — install `g++` (or `libstdc++-dev`), or create the symlink
manually pointing at your `libstdc++.so.6` and add its directory to `CGO_LDFLAGS`.

## Configure

```bash
cp .env.example .env
# edit .env: set DATA_DIR, and AI_* if you want natural-language queries
```

`AI_*` is optional. Without it the app still runs (SQL + table browsing); the NL
box reports "AI not configured". The AI layer is provider-agnostic (OpenAI-compatible
chat completions); initially configured for Ollama cloud.

## Run

```bash
go run .
# open http://localhost:8080
```

Reload (re-materialize from disk) with the **Reload** button in the header, or
`GET /reload`.

## How it works

- **UI**: Go + `chi` + `templ` + HTMX, server-side search/sort/paginate (200 rows/page).
- **SQL box**: schema defaults to the active app; results are wrapped with a global
  `ILIKE` search, `ORDER BY` sort and `LIMIT 200 OFFSET N` pagination.
- **Open table**: for a temporal table, defaults to *Current*; toggle to *All*
  (default sort `<entity>_id, modified_at DESC`), with `start_at`/`end_at`
  hidden in Current view. A plain (non-temporal) table has no toggle — it's
  just the whole table, unsorted by default.
- **NL**: the active app's DDL is sent to the model, along with any prompt
  additions from `.queryer` overlay files (dataset-wide at `DATA_DIR/.queryer`,
  schema-specific at `DATA_DIR/<app>/.queryer`); it must return a single
  read-only SELECT, shown above results and validated before execution.
- **Safety** (applies to both the SQL box and NL output): comments stripped, single
  statement only, must start with `SELECT`/`WITH`, DDL/DML keywords rejected, then
  `EXPLAIN` parse-checked. Result sets over 5,000,000 rows are rejected with an
  actionable error.

## Layout

```
main.go                     wiring + HTTP server
internal/config/            .env / env loading, slog
internal/model/             shared types
internal/db/                DuckDB open, materialization, reload, DDL, query exec
internal/query/             read-only validation + search/sort/paginate wrapping
internal/nl/                NLToSQL interface + OpenAI-compatible client
internal/web/               chi handlers + templ templates + static assets
internal/web/static/        htmx.min.js, style.css (embedded)
```

## Held in reserve (not implemented)

- NL sample-rows toggle (send a few rows per table) if SQL accuracy is poor.
- Sort-by-size toggle in the table list.
- `fsnotify` auto-reload (manual Reload is used instead).
- Single-file `entity.csv` (no-suffix) entities.