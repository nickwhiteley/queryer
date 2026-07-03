// Package model defines the shared domain types passed between the
// DuckDB, query, NL and web layers.
package model

// App is a top-level data scope; its Name maps 1:1 to a DuckDB schema and to a
// folder under DATA_DIR.
type App struct {
	Name string
}

// TableInfo describes one materialized table in an app/schema. It may be an
// SCD2 temporal table (has modified_at, start_at/end_at) or, if the source
// CSVs had no modified_at column, a plain fact table loaded as-is (Q14).
// CurrentCount is cached at load (and on reload), not computed per click.
type TableInfo struct {
	Schema       string // app/schema name
	Name         string // entity name (no suffix)
	CurrentCount int64  // current-row count if Temporal, else total row count
	Temporal     bool   // true if this table has SCD2 start_at/end_at wrapping
}

// Column is a result-set column with its DuckDB type name.
type Column struct {
	Name string
	Type string
}

// QueryResult is a page of rows plus the metadata the UI needs to render the
// grid (total count, pagination, active search/sort).
type QueryResult struct {
	Columns []Column
	Rows    [][]any

	Total    int64 // total rows matching the (search-filtered) query, pre-pagination
	Offset   int
	PageSize int

	// Active UI state, echoed back so the grid can render controls in the right state.
	Search  string
	SortCol string
	SortDir string // "asc" | "desc" | ""
}

// HasRows reports whether the page contains any rows.
func (r QueryResult) HasRows() bool { return len(r.Rows) > 0 }
