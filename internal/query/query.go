// Package query validates user/AI SQL and wraps it with search, sort and
// pagination against the materialized DuckDB tables.
package query

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"queryer/internal/db"
	"queryer/internal/model"
)

// SortTerm is one ORDER BY column. The query layer validates Col against the
// discovered result columns and Dir against {asc, desc}; invalid terms are
// dropped rather than applied.
type SortTerm struct {
	Col string
	Dir string
}

// Queryer runs validated queries through DuckDB under the read lock.
type Queryer struct {
	db *db.DB
}

// New returns a Queryer backed by the given DB.
func New(d *db.DB) *Queryer { return &Queryer{db: d} }

// ValidateAndParse runs the pure read-only allowlist check (Q11) and then an
// EXPLAIN against DuckDB to confirm the statement parses. Used for user-typed
// and NL-generated SQL before Run.
func (q *Queryer) ValidateAndParse(ctx context.Context, sqlText string) error {
	if err := Validate(sqlText); err != nil {
		return err
	}
	return q.db.Explain(ctx, sqlText)
}

// Run wraps innerSQL as a subquery and returns one paginated page plus the
// total count and active UI state. innerSQL must already be validated+parsed
// (for user/AI input) or be a trusted, server-built SELECT (for open-table).
func (q *Queryer) Run(ctx context.Context, innerSQL, search string, sorts []SortTerm, page, pageSize int) (model.QueryResult, error) {
	if pageSize <= 0 {
		pageSize = 200
	}
	if page < 1 {
		page = 1
	}
	offset := (page - 1) * pageSize
	search = strings.TrimSpace(search)

	var res model.QueryResult
	err := q.db.UnderReadLock(func() error {
		// 1. Discover the inner result columns (LIMIT 0 returns no rows).
		cols, _, err := q.db.ExecSelect(ctx, "SELECT * FROM ("+innerSQL+") AS __q LIMIT 0")
		if err != nil {
			return err
		}

		// 2. Global substring search across every column (Q7).
		filter := ""
		if search != "" {
			ors := make([]string, 0, len(cols))
			pat := quoteStr("%" + escapeLike(search) + "%")
			for _, c := range cols {
				ors = append(ors, fmt.Sprintf("CAST(%s AS VARCHAR) ILIKE %s ESCAPE '\\'", quoteIdent(c.Name), pat))
			}
			filter = "WHERE " + strings.Join(ors, " OR ")
		}

		// 3. Validate + build ORDER BY from requested sorts.
		colSet := make(map[string]bool, len(cols))
		for _, c := range cols {
			colSet[strings.ToLower(c.Name)] = true
		}
		var orderParts, activeCols, activeDirs []string
		for _, s := range sorts {
			dir := strings.ToLower(strings.TrimSpace(s.Dir))
			if dir != "asc" && dir != "desc" {
				dir = "asc"
			}
			if s.Col == "" || !colSet[strings.ToLower(s.Col)] {
				continue
			}
			orderParts = append(orderParts, quoteIdent(s.Col)+" "+strings.ToUpper(dir))
			activeCols = append(activeCols, s.Col)
			activeDirs = append(activeDirs, dir)
		}
		order := ""
		if len(orderParts) > 0 {
			order = "ORDER BY " + strings.Join(orderParts, ", ")
		}

		// 4. Count (single scan, no sort). Apply the 10k guard (Q11).
		countSQL := "SELECT count(*) FROM (" + innerSQL + ") AS __q " + filter
		total, err := q.db.ExecScalarInt(ctx, countSQL)
		if err != nil {
			return err
		}
		if total > db.MaxResultRows {
			return &TooLargeError{Rows: total}
		}

		// 5. Page.
		pageSQL := fmt.Sprintf("SELECT * FROM (%s) AS __q %s %s LIMIT %d OFFSET %d",
			innerSQL, filter, order, pageSize, offset)
		_, rows, err := q.db.ExecSelect(ctx, pageSQL)
		if err != nil {
			return err
		}

		res = model.QueryResult{
			Columns:  cols,
			Rows:     rows,
			Total:    total,
			Offset:   offset,
			PageSize: pageSize,
		}
		if search != "" {
			res.Search = search
		}
		if len(activeCols) > 0 {
			res.SortCol = activeCols[0]
			res.SortDir = activeDirs[0]
		}
		return nil
	})
	return res, err
}

// TooLargeError is returned when the unpaginated result set exceeds the guard.
type TooLargeError struct{ Rows int64 }

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("result set too large (%d rows); add a WHERE/LIMIT to narrow (max %d)", e.Rows, db.MaxResultRows)
}

// IsTooLarge reports whether err is a *TooLargeError.
func IsTooLarge(err error) bool {
	var t *TooLargeError
	return errors.As(err, &t)
}

// ---------------------------------------------------------------------------
// Validation: pure read-only allowlist (Q11).
// ---------------------------------------------------------------------------

var forbiddenKeywords = map[string]bool{
	"INSERT": true, "UPDATE": true, "DELETE": true, "CREATE": true, "DROP": true,
	"ALTER": true, "TRUNCATE": true, "COPY": true, "ATTACH": true, "DETACH": true,
	"EXPORT": true, "IMPORT": true, "PRAGMA": true, "MERGE": true, "REPLACE": true,
	"VACUUM": true, "CHECKPOINT": true, "CALL": true, "PREPARE": true, "EXECUTE": true,
	"DEALLOCATE": true, "LOAD": true, "USE": true, "SET": true, "BEGIN": true,
	"COMMIT": true, "ROLLBACK": true, "SAVEPOINT": true,
}

var wordRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// Validate applies the read-only allowlist: strip comments, require a single
// statement, require it to start with SELECT or WITH, and reject forbidden
// keywords anywhere in the statement.
func Validate(sqlText string) error {
	cleaned := stripComments(sqlText)
	stmts := splitStatements(cleaned)
	if len(stmts) == 0 {
		return errors.New("empty query")
	}
	if len(stmts) > 1 {
		return errors.New("only a single statement is allowed")
	}
	stmt := stmts[0]
	first := strings.ToUpper(firstToken(stmt))
	if first != "SELECT" && first != "WITH" {
		return fmt.Errorf("only read-only SELECT queries are allowed (statement starts with %q)", first)
	}
	for _, tok := range wordRe.FindAllString(stmt, -1) {
		if forbiddenKeywords[strings.ToUpper(tok)] {
			return fmt.Errorf("statement contains forbidden keyword %q", strings.ToUpper(tok))
		}
	}
	return nil
}

// stripComments removes -- line comments and /* */ block comments while
// respecting single-quoted string literals (so '--' inside a string survives).
func stripComments(s string) string {
	var b strings.Builder
	inStr := false
	i := 0
	for i < len(s) {
		c := s[i]
		if inStr {
			b.WriteByte(c)
			if c == '\'' {
				// doubled quote is an escaped quote, not a terminator
				if i+1 < len(s) && s[i+1] == '\'' {
					b.WriteByte('\'')
					i += 2
					continue
				}
				inStr = false
			}
			i++
			continue
		}
		switch {
		case c == '\'':
			inStr = true
			b.WriteByte(c)
			i++
		case c == '-' && i+1 < len(s) && s[i+1] == '-':
			// line comment: skip to end of line
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			// block comment: skip to */
			i += 2
			for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			i += 2
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// splitStatements splits on top-level semicolons, respecting single-quoted
// string literals. Empty trailing fragments are ignored.
func splitStatements(s string) []string {
	var out []string
	var cur strings.Builder
	inStr := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			cur.WriteByte(c)
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					cur.WriteByte('\'')
					i++
					continue
				}
				inStr = false
			}
			continue
		}
		switch c {
		case '\'':
			inStr = true
			cur.WriteByte(c)
		case ';':
			if strings.TrimSpace(cur.String()) != "" {
				out = append(out, cur.String())
			}
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	if strings.TrimSpace(cur.String()) != "" {
		out = append(out, cur.String())
	}
	return out
}

// firstToken returns the first identifier/keyword of stmt, skipping leading
// whitespace and opening parentheses (so "(SELECT ...)" is still SELECT).
func firstToken(stmt string) string {
	s := strings.TrimLeft(stmt, " \t\r\n(")
	m := wordRe.FindString(s)
	return m
}

// ---------------------------------------------------------------------------
// SQL-fragment helpers (local copies; same quoting rules as db package).
// ---------------------------------------------------------------------------

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func quoteStr(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// escapeLike escapes ILIKE special characters so the search term is matched
// literally; combined with ESCAPE '\' in the generated pattern.
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "%", `\%`)
	s = strings.ReplaceAll(s, "_", `\_`)
	return s
}
