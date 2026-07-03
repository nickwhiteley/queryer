package web

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"queryer/internal/db"
	"queryer/internal/model"
	"queryer/internal/nl"
	"queryer/internal/query"
)

//go:embed static
var staticFS embed.FS

const pageSize = 200

// Server wires the db/query/nl layers to HTTP.
type Server struct {
	dbx          *db.DB
	q            *query.Queryer
	nlx          nl.NLToSQL // may be nil when AI unconfigured
	aiConfigured bool

	cacheMu        sync.Mutex
	ddlCache       map[string]string // app -> cached DDL for the NL prompt
	datasetPrompt  *string           // cached DATA_DIR/.queryer content; nil = not yet loaded
	appPromptCache map[string]string // app -> cached DATA_DIR/<app>/.queryer content
}

// New builds a Server. nlx may be nil when AI is not configured.
func New(d *db.DB, q *query.Queryer, n nl.NLToSQL, aiConfigured bool) *Server {
	return &Server{
		dbx: d, q: q, nlx: n, aiConfigured: aiConfigured,
		ddlCache:       map[string]string{},
		appPromptCache: map[string]string{},
	}
}

// Routes returns the HTTP handler.
func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(s.logMW)
	r.Use(middleware.Recoverer)

	r.Get("/", s.index)
	r.Get("/tables", s.tableList)
	r.Get("/reload", s.reload)
	r.Get("/apps/{app}/tables/{entity}", s.openTable)
	r.Post("/apps/{app}/sql", s.runSQL)
	r.Post("/apps/{app}/nl", s.runNL)
	r.Get("/apps/{app}/results", s.results)

	sub, _ := fs.Sub(staticFS, "static")
	r.Handle("/static/*", http.StripPrefix("/static/", http.FileServer(http.FS(sub))))
	return r
}

// index renders the full page for the first available app.
func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	apps := s.dbx.ListApps()
	active := ""
	var tables []model.TableInfo
	if len(apps) > 0 {
		active = apps[0].Name
		tables = s.dbx.ListTables(active)
	}
	Page(PageData{
		Apps:         apps,
		ActiveApp:    active,
		AIConfigured: s.aiConfigured,
		LoadedAt:     s.dbx.LoadedAt(),
		Tables:       tables,
	}).Render(r.Context(), w)
}

// tableList renders the table-list partial for a selected app (app switch).
func (s *Server) tableList(w http.ResponseWriter, r *http.Request) {
	app := r.URL.Query().Get("app")
	if app == "" {
		http.Error(w, "missing app", http.StatusBadRequest)
		return
	}
	TableList(app, s.dbx.ListTables(app)).Render(r.Context(), w)
}

// openTable renders the first page of a table (current by default).
func (s *Server) openTable(w http.ResponseWriter, r *http.Request) {
	app := chi.URLParam(r, "app")
	entity := chi.URLParam(r, "entity")
	view := r.URL.Query().Get("view")
	if view != "all" {
		view = "current"
	}
	v := ResultView{App: app, Mode: "table", Entity: entity, View: view, Temporal: s.dbx.IsTemporal(app, entity)}
	s.renderResult(w, r, v, 1, "", "", "")
}

// runSQL validates and runs the user's SQL.
func (s *Server) runSQL(w http.ResponseWriter, r *http.Request) {
	app := chi.URLParam(r, "app")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	sqlText := strings.TrimSpace(r.FormValue("sql"))
	if sqlText == "" {
		Results(ResultView{App: app, Mode: "sql", Error: "empty query"}).Render(r.Context(), w)
		return
	}
	if err := s.q.ValidateAndParse(r.Context(), sqlText); err != nil {
		Results(ResultView{App: app, Mode: "sql", SQL: sqlText, Error: err.Error()}).Render(r.Context(), w)
		return
	}
	v := ResultView{App: app, Mode: "sql", SQL: sqlText}
	s.renderResult(w, r, v, 1, "", "", "")
}

// runNL generates SQL from the question, validates it, and runs it.
func (s *Server) runNL(w http.ResponseWriter, r *http.Request) {
	app := chi.URLParam(r, "app")
	if s.nlx == nil {
		Results(ResultView{App: app, Error: "AI not configured"}).Render(r.Context(), w)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	question := strings.TrimSpace(r.FormValue("question"))
	if question == "" {
		Results(ResultView{App: app, Error: "empty question"}).Render(r.Context(), w)
		return
	}
	ddl, err := s.ddlFor(r.Context(), app)
	if err != nil {
		Results(ResultView{App: app, Error: "schema unavailable: " + err.Error()}).Render(r.Context(), w)
		return
	}
	if ddl == "" {
		Results(ResultView{App: app, Error: "no tables in this app to query"}).Render(r.Context(), w)
		return
	}
	datasetPrompt, err := s.datasetPromptFor()
	if err != nil {
		slog.Warn("dataset .queryer read failed; continuing without it", "err", err)
	}
	appPrompt, err := s.appPromptFor(app)
	if err != nil {
		slog.Warn("app .queryer read failed; continuing without it", "app", app, "err", err)
	}
	sqlText, err := s.nlx.Generate(r.Context(), ddl, app, question, nl.PromptOverlay{Dataset: datasetPrompt, App: appPrompt})
	if err != nil {
		Results(ResultView{App: app, Error: "AI request failed: " + err.Error()}).Render(r.Context(), w)
		return
	}
	v := ResultView{App: app, Mode: "sql", SQL: sqlText, GeneratedSQL: sqlText}
	if err := s.q.ValidateAndParse(r.Context(), sqlText); err != nil {
		v.Error = "generated SQL is invalid: " + err.Error()
		Results(v).Render(r.Context(), w)
		return
	}
	s.renderResult(w, r, v, 1, "", "", "")
}

// results handles pagination/sort/search for an already-open result set. The
// source context (mode/entity/view/sql) arrives from the included #res-ctx form
// merged into the query string by htmx; search/sort/dir/page are link params.
func (s *Server) results(w http.ResponseWriter, r *http.Request) {
	app := chi.URLParam(r, "app")
	q := r.URL.Query()
	mode := q.Get("mode")
	page := atoiDefault(q.Get("page"), 1)
	search := q.Get("search")
	sortCol := q.Get("sort")
	sortDir := q.Get("dir")

	if mode == "table" {
		entity := q.Get("entity")
		v := ResultView{App: app, Mode: "table", Entity: entity, View: orDefault(q.Get("view"), "current"), Temporal: s.dbx.IsTemporal(app, entity)}
		s.renderResult(w, r, v, page, search, sortCol, sortDir)
		return
	}
	// sql mode
	v := ResultView{App: app, Mode: "sql", SQL: q.Get("sql")}
	if strings.TrimSpace(v.SQL) == "" {
		Results(ResultView{App: app, Error: "no SQL context"}).Render(r.Context(), w)
		return
	}
	if err := s.q.ValidateAndParse(r.Context(), v.SQL); err != nil {
		v.Error = err.Error()
		Results(v).Render(r.Context(), w)
		return
	}
	s.renderResult(w, r, v, page, search, sortCol, sortDir)
}

// reload re-materializes the DB and bounces back to the index page.
func (s *Server) reload(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if err := s.dbx.Materialize(); err != nil {
		slog.Error("reload failed", "err", err)
		http.Error(w, "reload failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.cacheMu.Lock()
	s.ddlCache = map[string]string{}
	s.datasetPrompt = nil
	s.appPromptCache = map[string]string{}
	s.cacheMu.Unlock()
	slog.Info("reload complete", "took", time.Since(start))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// renderResult builds the inner SQL + sorts, runs the query, and renders the
// Results partial, capturing any error into the view.
func (s *Server) renderResult(w http.ResponseWriter, r *http.Request, v ResultView, page int, search, sortCol, sortDir string) {
	inner := s.innerSQL(v)
	sorts := s.buildSorts(v, sortCol, sortDir)
	res, err := s.q.Run(r.Context(), inner, search, sorts, page, pageSize)
	if err != nil {
		v.Error = errString(err)
		Results(v).Render(r.Context(), w)
		return
	}
	v.Result = res
	Results(v).Render(r.Context(), w)
}

// innerSQL builds the SELECT to be wrapped/paginated.
func (s *Server) innerSQL(v ResultView) string {
	if v.Mode == "sql" {
		return v.SQL
	}
	fq := fmt.Sprintf(`SELECT * FROM %s.%s`, quoteIdent(v.App), quoteIdent(v.Entity))
	if !v.Temporal || v.View == "all" {
		return fq
	}
	return fq + " WHERE now() BETWEEN start_at AND end_at"
}

// buildSorts resolves the ORDER BY terms. A user-clicked sort wins; otherwise
// a temporal table's "all" view gets its agreed compound default (Q8);
// everything else (including plain fact tables, which have no modified_at)
// is unsorted.
func (s *Server) buildSorts(v ResultView, sortCol, sortDir string) []query.SortTerm {
	if sortCol != "" {
		return []query.SortTerm{{Col: sortCol, Dir: sortDir}}
	}
	if v.Mode == "table" && v.Temporal && v.View == "all" {
		return []query.SortTerm{{Col: v.Entity + "_id", Dir: "asc"}, {Col: "modified_at", Dir: "desc"}}
	}
	return nil
}

// ddlFor returns the cached DDL for the app, building it lazily.
func (s *Server) ddlFor(ctx context.Context, app string) (string, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if d, ok := s.ddlCache[app]; ok {
		return d, nil
	}
	d, err := s.dbx.DDL(ctx, app)
	if err != nil {
		return "", err
	}
	s.ddlCache[app] = d
	return d, nil
}

// datasetPromptFor returns the cached DATA_DIR/.queryer content, reading it
// lazily. A read failure is returned to the caller to log, but the NL feature
// should still proceed with an empty overlay rather than fail (Q12).
func (s *Server) datasetPromptFor() (string, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if s.datasetPrompt != nil {
		return *s.datasetPrompt, nil
	}
	p, err := s.dbx.DatasetPrompt()
	if err != nil {
		return "", err
	}
	s.datasetPrompt = &p
	return p, nil
}

// appPromptFor returns the cached DATA_DIR/<app>/.queryer content, reading it
// lazily.
func (s *Server) appPromptFor(app string) (string, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if p, ok := s.appPromptCache[app]; ok {
		return p, nil
	}
	p, err := s.dbx.AppPrompt(app)
	if err != nil {
		return "", err
	}
	s.appPromptCache[app] = p
	return p, nil
}

func errString(err error) string {
	if query.IsTooLarge(err) {
		return err.Error()
	}
	return "query failed: " + err.Error()
}

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return def
	}
	return n
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// logMW is a minimal slog request logger (method/path/duration).
func (s *Server) logMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		slog.Info("http", "method", r.Method, "path", r.URL.Path, "ms", time.Since(start).Milliseconds())
	})
}
