// Package db owns the DuckDB connection: startup materialization of temporal
// tables, table listing with cached counts, query execution, and reload.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	_ "github.com/marcboeker/go-duckdb" // registers the "duckdb" database/sql driver

	"queryer/internal/model"
)

// MaxResultRows is the safety ceiling (Q11). A query whose unpaginated result
// set exceeds this is rejected with an actionable error instead of OOMing.
const MaxResultRows = 20000000

// DB wraps a single shared in-memory DuckDB connection.
type DB struct {
	db *sql.DB

	mu       sync.RWMutex        // reload takes write; queries take read
	loaded   time.Time           // snapshot timestamp, shown in the UI ("loaded at")
	apps     []string            // materialized app/schema names, sorted
	tables   map[string][]string // app -> sorted entity names
	counts   map[string]int64    // "app|entity" -> cached row count (current rows if temporal, else total)
	temporal map[string]bool     // "app|entity" -> true if materialized as an SCD2 temporal table (Q14)
	dataDir  string
}

// Open opens the in-memory DuckDB and pins a single persistent connection so the
// materialized tables are visible to every later query.
func Open(dataDir string) (*DB, error) {
	sqlDB, err := sql.Open("duckdb", "")
	if err != nil {
		return nil, fmt.Errorf("open duckdb: %w", err)
	}
	// A single connection is kept alive for the lifetime of the process so the
	// in-memory database (and its materialized tables) is never reset.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxLifetime(0)
	sqlDB.SetConnMaxIdleTime(0)

	d := &DB{
		db:      sqlDB,
		tables:  map[string][]string{},
		counts:  map[string]int64{},
		dataDir: dataDir,
	}
	return d, nil
}

// Close releases the underlying connection.
func (d *DB) Close() error { return d.db.Close() }

// LoadedAt reports when the current snapshot was materialized.
func (d *DB) LoadedAt() time.Time {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.loaded
}

// Materialize scans DATA_DIR and builds one temporal table per entity. It is
// the single routine used at startup and on reload.
func (d *DB) Materialize() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.materializeLocked()
}

func (d *DB) materializeLocked() error {
	// Drop any previously materialized schemas so reload starts clean.
	for _, app := range d.apps {
		if _, err := d.db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, quoteIdent(app))); err != nil {
			slog.Warn("drop schema failed on reload", "app", app, "err", err)
		}
	}
	d.apps = nil
	d.tables = map[string][]string{}
	d.counts = map[string]int64{}
	d.temporal = map[string]bool{}

	entries, err := os.ReadDir(d.dataDir)
	if err != nil {
		return fmt.Errorf("read data dir: %w", err)
	}

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		app := e.Name()
		if err := d.materializeAppLocked(app); err != nil {
			// skip-and-warn per Q13: a bad app doesn't abort the whole load.
			slog.Warn("materialize app failed, skipping", "app", app, "err", err)
			continue
		}
	}
	d.apps = sortStrings(d.apps)
	d.loaded = time.Now()
	slog.Info("materialization complete", "apps", len(d.apps), "loaded_at", d.loaded)
	return nil
}

func (d *DB) materializeAppLocked(app string) error {
	dir := filepath.Join(d.dataDir, app)
	entities, err := discoverEntities(dir)
	if err != nil {
		return fmt.Errorf("discover entities: %w", err)
	}
	if len(entities) == 0 {
		slog.Warn("app folder has no matching entity files, skipping (won't appear in the app list); files must be named <entity>-<suffix>.csv, e.g. user_org-2024-01-01.csv", "app", app, "dir", dir)
		return nil
	}

	if _, err := d.db.Exec(fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS %s`, quoteIdent(app))); err != nil {
		return fmt.Errorf("create schema: %w", err)
	}

	var built []string
	for _, entity := range entities {
		idCol := entity + "_id"
		glob := filepath.Join(dir, entity+"-*")
		full := quoteIdent(app) + "." + quoteIdent(entity)

		// A table with no modified_at column isn't a shadow log — it's assumed
		// to be a plain, continually-appended fact table and loaded as-is,
		// with no SCD2 start_at/end_at wrapping (Q14).
		temporal, err := d.csvHasColumn(glob, "modified_at")
		if err != nil {
			slog.Warn("inspect entity columns failed, skipping", "app", app, "entity", entity, "err", err)
			continue
		}

		var q string
		if temporal {
			q = fmt.Sprintf(
				`CREATE TABLE %s AS
SELECT *,
       modified_at::TIMESTAMP AS start_at,
       COALESCE(LAG(modified_at::TIMESTAMP, 1) OVER (PARTITION BY %s ORDER BY modified_at::TIMESTAMP DESC),
                CAST('9999-12-31' AS TIMESTAMP)) AS end_at
FROM read_csv(%s, union_by_name=TRUE)`,
				full, quoteIdent(idCol), quoteStr(glob),
			)
		} else {
			q = fmt.Sprintf(`CREATE TABLE %s AS SELECT * FROM read_csv(%s, union_by_name=TRUE)`,
				full, quoteStr(glob))
		}
		if _, err := d.db.Exec(q); err != nil {
			slog.Warn("materialize entity failed, skipping", "app", app, "entity", entity, "err", err)
			continue
		}

		// Cache the row count for the table list (Q16): current rows for a
		// temporal table, total rows for a plain fact table.
		countQ := fmt.Sprintf(`SELECT count(*) FROM %s`, full)
		if temporal {
			countQ = fmt.Sprintf(`SELECT count(*) FROM %s WHERE now() BETWEEN start_at AND end_at`, full)
		}
		var n int64
		if err := d.db.QueryRow(countQ).Scan(&n); err != nil {
			slog.Warn("count rows failed", "app", app, "entity", entity, "err", err)
			n = 0
		}
		d.counts[app+"|"+entity] = n
		d.temporal[app+"|"+entity] = temporal
		built = append(built, entity)
		slog.Info("materialized", "app", app, "entity", entity, "temporal", temporal, "rows", n)
	}

	if len(built) == 0 {
		// every entity failed: drop the now-empty schema to avoid a ghost app.
		d.db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, quoteIdent(app)))
		return nil
	}
	d.tables[app] = sortStrings(built)
	d.apps = append(d.apps, app)
	return nil
}

// csvHasColumn reports whether read_csv(glob) would produce a column named
// col (case-insensitive), without reading any data rows.
func (d *DB) csvHasColumn(glob, col string) (bool, error) {
	q := fmt.Sprintf(`SELECT * FROM read_csv(%s, union_by_name=TRUE) LIMIT 0`, quoteStr(glob))
	rows, err := d.db.Query(q)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return false, err
	}
	for _, c := range cols {
		if strings.EqualFold(c, col) {
			return true, nil
		}
	}
	return false, nil
}

// ListApps returns the materialized app/schema names, sorted.
func (d *DB) ListApps() []model.App {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]model.App, 0, len(d.apps))
	for _, a := range d.apps {
		out = append(out, model.App{Name: a})
	}
	return out
}

// ListTables returns the materialized entities for an app with cached current
// counts, sorted by name.
func (d *DB) ListTables(app string) []model.TableInfo {
	d.mu.RLock()
	defer d.mu.RUnlock()
	entities := d.tables[app]
	out := make([]model.TableInfo, 0, len(entities))
	for _, e := range entities {
		out = append(out, model.TableInfo{
			Schema:       app,
			Name:         e,
			CurrentCount: d.counts[app+"|"+e],
			Temporal:     d.temporal[app+"|"+e],
		})
	}
	return out
}

// IsTemporal reports whether app.entity was materialized as an SCD2 temporal
// table (has modified_at) rather than loaded as-is (Q14).
func (d *DB) IsTemporal(app, entity string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.temporal[app+"|"+entity]
}

// DDL returns CREATE TABLE-ish definitions for the app's materialized tables,
// for the NL prompt. Uses DESCRIBE to reconstruct column names+types without
// persisting the original DDL.
func (d *DB) DDL(ctx context.Context, app string) (string, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	var b strings.Builder
	for _, e := range d.tables[app] {
		full := quoteIdent(app) + "." + quoteIdent(e)
		q := fmt.Sprintf(`DESCRIBE SELECT * FROM %s`, full)
		rows, err := d.db.QueryContext(ctx, q)
		if err != nil {
			return "", fmt.Errorf("describe %s.%s: %w", app, e, err)
		}
		fmt.Fprintf(&b, "CREATE TABLE %s (\n", full)
		first := true
		for rows.Next() {
			var colName, colType, null, key, extra, def sql.NullString
			if err := rows.Scan(&colName, &colType, &null, &key, &def, &extra); err != nil {
				rows.Close()
				return "", fmt.Errorf("scan describe: %w", err)
			}
			if !first {
				b.WriteString(",\n")
			}
			first = false
			fmt.Fprintf(&b, "  %s %s", quoteIdent(colName.String), colType.String)
		}
		rows.Close()
		b.WriteString("\n);\n\n")
	}
	return b.String(), nil
}

// promptFileName is the optional overlay file that supplies dataset- or
// schema-specific additions to the NL system prompt (Q12).
const promptFileName = ".queryer"

// DatasetPrompt returns the contents of <DATA_DIR>/.queryer (dataset-wide NL
// prompt rules), or "" if the file doesn't exist.
func (d *DB) DatasetPrompt() (string, error) {
	return readPromptFile(filepath.Join(d.dataDir, promptFileName))
}

// AppPrompt returns the contents of <DATA_DIR>/<app>/.queryer (schema-specific
// NL prompt rules), or "" if the file doesn't exist.
func (d *DB) AppPrompt(app string) (string, error) {
	return readPromptFile(filepath.Join(d.dataDir, app, promptFileName))
}

func readPromptFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// UnderReadLock runs fn while holding the read lock, so a reload cannot drop
// tables mid-query. Reload takes the write lock.
func (d *DB) UnderReadLock(fn func() error) error {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return fn()
}

// ExecSelect runs a SELECT and returns columns + typed rows. The caller owns
// locking (use UnderReadLock for multi-statement atomicity).
func (d *DB) ExecSelect(ctx context.Context, sqlText string) ([]model.Column, [][]any, error) {
	rows, err := d.db.QueryContext(ctx, sqlText)
	if err != nil {
		return nil, nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()

	names, err := rows.Columns()
	if err != nil {
		return nil, nil, err
	}
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, nil, err
	}
	cols := make([]model.Column, len(names))
	for i := range names {
		cols[i] = model.Column{Name: names[i], Type: types[i].DatabaseTypeName()}
	}

	var out [][]any
	for rows.Next() {
		vals := make([]any, len(names))
		ptrs := make([]any, len(names))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, fmt.Errorf("scan: %w", err)
		}
		normalize(vals)
		out = append(out, vals)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return cols, out, nil
}

// ExecScalarInt runs a query returning a single integer (e.g. count(*)).
func (d *DB) ExecScalarInt(ctx context.Context, sqlText string) (int64, error) {
	var n int64
	err := d.db.QueryRowContext(ctx, sqlText).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("scalar: %w", err)
	}
	return n, nil
}

// Explain runs EXPLAIN <sql> purely to validate that the statement parses and
// is executable; used by the query validator. Returns an error on bad SQL.
func (d *DB) Explain(ctx context.Context, sqlText string) error {
	_, err := d.db.ExecContext(ctx, "EXPLAIN "+sqlText)
	return err
}

// normalize converts driver-specific values into JSON/templ-friendly forms
// (notably []byte -> string).
func normalize(vals []any) {
	for i, v := range vals {
		if b, ok := v.([]byte); ok {
			vals[i] = string(b)
		}
	}
}

// discoverEntities returns the distinct entity prefixes present in a folder,
// where each entity is a set of files named "<entity>-<rest>.csv". Files
// without a '-' (no timestamp separator) are skipped per the Q5 convention.
func discoverEntities(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	set := map[string]struct{}{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".csv") {
			continue
		}
		base := strings.TrimSuffix(name, ".csv")
		idx := strings.Index(base, "-")
		if idx <= 0 { // no separator, or empty entity name
			slog.Debug("skip file: no entity separator", "file", name)
			continue
		}
		set[base[:idx]] = struct{}{}
	}
	return sortStrings(mapKeys(set)), nil
}

func mapKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func sortStrings(in []string) []string {
	sort.Strings(in)
	return in
}

// quoteIdent wraps an identifier in double quotes, doubling any embedded
// double quotes.
func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// quoteStr wraps a string literal in single quotes, doubling embedded quotes.
func quoteStr(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
