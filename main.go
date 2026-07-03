// Command queryer runs the local DuckDB query web app.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"queryer/internal/config"
	"queryer/internal/db"
	"queryer/internal/nl"
	"queryer/internal/query"
	"queryer/internal/web"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("config error", "err", err)
		os.Exit(1)
	}
	cfg.SetupLogger()
	slog.Info("starting", "data_dir", cfg.DataDir, "port", cfg.Port)

	d, err := db.Open(cfg.DataDir)
	if err != nil {
		slog.Error("open duckdb", "err", err)
		os.Exit(1)
	}
	defer d.Close()
	if err := d.Materialize(); err != nil {
		slog.Error("materialize", "err", err)
		os.Exit(1)
	}

	q := query.New(d)

	var nler nl.NLToSQL
	if cfg.AIconfigured() {
		nler = nl.NewClient(cfg.AIBaseURL, cfg.AIModel, cfg.AIAPIKey, cfg.AITimeout)
		slog.Info("ai configured", "base_url", cfg.AIBaseURL, "model", cfg.AIModel, "timeout", cfg.AITimeout)
	} else {
		slog.Warn("ai not configured; NL box disabled (set AI_BASE_URL/AI_MODEL/AI_API_KEY to enable)")
	}

	srv := web.New(d, q, nler, cfg.AIconfigured())
	httpSrv := &http.Server{Addr: ":" + cfg.Port, Handler: srv.Routes()}

	go func() {
		slog.Info("listening", "addr", httpSrv.Addr)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("listen failed", "err", err)
			os.Exit(1)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	slog.Info("shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
}
