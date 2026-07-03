// Package config loads runtime configuration from .env / process environment.
package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/joho/godotenv"
)

// Config holds all runtime settings. AI fields are optional: the app still
// boots for SQL/table browsing when AI is unconfigured (the NL box reports
// "AI not configured" instead of executing).
type Config struct {
	DataDir  string // required: folder containing per-app subfolders
	Port     string // HTTP port, default 8080
	LogLevel slog.Level

	// AI / NL-to-SQL (optional). Provider-agnostic OpenAI-compatible client.
	AIBaseURL string // OpenAI-compatible API root, e.g. https://ollama.com/v1
	AIModel   string
	AIAPIKey  string
	AITimeout time.Duration // per-request timeout; default 120s (reasoning models can be slow)
}

// Load reads .env if present, then overlays process environment, applies
// defaults, and validates required fields.
func Load() (Config, error) {
	// .env is optional: present -> loaded; absent -> fall back to process env.
	if _, err := os.Stat(".env"); err == nil {
		if err := godotenv.Load(); err != nil {
			return Config{}, fmt.Errorf("load .env: %w", err)
		}
	}

	cfg := Config{
		DataDir:   os.Getenv("DATA_DIR"),
		Port:      envOr("PORT", "8080"),
		AIBaseURL: os.Getenv("AI_BASE_URL"),
		AIModel:   os.Getenv("AI_MODEL"),
		AIAPIKey:  os.Getenv("AI_API_KEY"),
		AITimeout: time.Duration(envInt("AI_TIMEOUT", 120)) * time.Second,
	}

	cfg.LogLevel = parseLevel(envOr("LOG_LEVEL", "info"))

	if cfg.DataDir == "" {
		return cfg, fmt.Errorf("DATA_DIR is required (set it in .env or the environment)")
	}
	abs, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return cfg, fmt.Errorf("resolve DATA_DIR: %w", err)
	}
	cfg.DataDir = abs
	if info, err := os.Stat(cfg.DataDir); err != nil || !info.IsDir() {
		return cfg, fmt.Errorf("DATA_DIR %q is not an accessible directory", cfg.DataDir)
	}
	return cfg, nil
}

// AIconfigured reports whether the NL feature can call a model.
func (c Config) AIconfigured() bool {
	return c.AIBaseURL != "" && c.AIModel != ""
}

// SetupLogger configures the default slog logger at cfg.LogLevel writing JSON
// to stdout.
func (c Config) SetupLogger() {
	h := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: c.LogLevel})
	slog.SetDefault(slog.New(h))
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return def
	}
	return n
}

func parseLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
