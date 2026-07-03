package web

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"queryer/internal/model"
)

// nextDir returns the sort direction to request when the user clicks a column
// header: toggling the active column, otherwise defaulting to asc.
func nextDir(col, activeCol, activeDir string) string {
	if col == activeCol {
		if strings.EqualFold(activeDir, "asc") {
			return "desc"
		}
		return "asc"
	}
	return "asc"
}

// isActiveSort reports whether col is the currently sorted column.
func isActiveSort(col, activeCol string) bool { return col == activeCol }

// sortArrow returns the indicator for the active sort column.
func sortArrow(col, activeCol, activeDir string) string {
	if col != activeCol {
		return ""
	}
	if strings.EqualFold(activeDir, "desc") {
		return " ▼"
	}
	return " ▲"
}

// formatCell renders a cell value for HTML display.
func formatCell(v any) string {
	if v == nil {
		return ""
	}
	if t, ok := v.(time.Time); ok {
		return t.Format("2006-01-02 15:04:05")
	}
	return fmt.Sprint(v)
}

// hasMore reports whether there are more rows beyond the current page.
func hasMore(total int64, offset, pageSize int) bool {
	return total > int64(offset+pageSize)
}

// shouldHideTemporal reports whether the SCD2 window columns (start_at/end_at)
// should be hidden from the grid — only in the table "current" view of a
// temporal table (Q8). A plain fact table (Q14) never has these columns, and
// if it happened to have its own real columns named start_at/end_at, they
// must not be hidden.
func shouldHideTemporal(v ResultView) bool {
	return v.Mode == "table" && v.Temporal && v.View == "current"
}

// displayColumns returns the columns to render in the grid.
func displayColumns(v ResultView) []model.Column {
	if !shouldHideTemporal(v) {
		return v.Result.Columns
	}
	out := make([]model.Column, 0, len(v.Result.Columns))
	for _, c := range v.Result.Columns {
		if c.Name == "start_at" || c.Name == "end_at" {
			continue
		}
		out = append(out, c)
	}
	return out
}

// displayCells returns the cells of a row aligned with displayColumns.
func displayCells(v ResultView, row []any) []any {
	if !shouldHideTemporal(v) {
		return row
	}
	out := make([]any, 0, len(v.Result.Columns))
	for i, c := range v.Result.Columns {
		if c.Name == "start_at" || c.Name == "end_at" {
			continue
		}
		out = append(out, row[i])
	}
	return out
}

// minInt returns the smaller of two ints.
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// toggleClass highlights the active current/all view.
func toggleClass(view, target string) string {
	if view == target {
		return "active"
	}
	return ""
}

// tableListHref builds the sidebar link for a table: temporal tables default
// to the "current" view, plain fact tables (Q14) have no view concept at all.
func tableListHref(app string, t model.TableInfo) string {
	if t.Temporal {
		return fmt.Sprintf("/apps/%s/tables/%s?view=current", url.PathEscape(app), url.PathEscape(t.Name))
	}
	return fmt.Sprintf("/apps/%s/tables/%s", url.PathEscape(app), url.PathEscape(t.Name))
}

// tableCountLabel describes CurrentCount appropriately for the table's kind.
func tableCountLabel(t model.TableInfo) string {
	if t.Temporal {
		return fmt.Sprintf("%d current", t.CurrentCount)
	}
	return fmt.Sprintf("%d rows", t.CurrentCount)
}

// resultsSortURL builds the URL a column-header sort link points at.
func resultsSortURL(v ResultView, col, dir string) string {
	q := url.Values{}
	q.Set("sort", col)
	q.Set("dir", dir)
	q.Set("page", "1")
	return fmt.Sprintf("/apps/%s/results?%s", url.PathEscape(v.App), q.Encode())
}

// resultsPageURL builds the URL a prev/next link points at.
func resultsPageURL(v ResultView, page int) string {
	q := url.Values{}
	q.Set("page", fmt.Sprintf("%d", page))
	return fmt.Sprintf("/apps/%s/results?%s", url.PathEscape(v.App), q.Encode())
}
