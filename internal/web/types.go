// Package web renders the UI (chi handlers + templ templates) and wires the
// db/query/nl layers to HTTP.
package web

import (
	"time"

	"queryer/internal/model"
)

// PageData is the full document shell.
type PageData struct {
	Apps         []model.App
	ActiveApp    string
	AIConfigured bool
	LoadedAt     time.Time
	Tables       []model.TableInfo // tables for the active app (initial render)
}

// ResultView is everything the results partial needs, including the hidden
// context form so pagination/sort/search can re-run the same source query.
type ResultView struct {
	App          string
	Mode         string // "table" | "sql"
	Entity       string // table mode only
	View         string // "current" | "all" (table mode only, ignored unless Temporal)
	Temporal     bool   // table mode only: whether Entity has SCD2 start_at/end_at (Q14)
	SQL          string // sql mode: the validated inner SELECT
	GeneratedSQL string // NL mode: the model's SQL, shown above the grid
	Error        string
	Result       model.QueryResult
}
