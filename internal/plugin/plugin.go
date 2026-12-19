package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/GreenOnGrey/nabu-plugin-dashboards/migrations"
)

func LoadConfig() Config {
	addr := strings.TrimSpace(os.Getenv("HTTP_ADDR"))
	if addr == "" {
		addr = ":8080"
	}
	return Config{DatabaseURL: os.Getenv("DATABASE_URL"), Addr: addr, Version: os.Getenv("PLUGIN_VERSION"),
		CoreURL: strings.TrimRight(os.Getenv("NABU_CORE_URL"), "/")}
}

// Manifest is served at GET /plugin/manifest (FTR.NAB.PLG-0001 tech §3).
func (c Config) Manifest() map[string]any {
	v := c.Version
	if v == "" {
		v = "dev"
	}
	return map[string]any{
		"id": "dashboards", "name": "Dashboards", "version": v,
		"apiVersion": "1",
		"ui": map[string]any{
			"entry": "/plugins/dashboards/ui/remoteEntry.js", "uiKit": "1.30.1",
			"sections":      []map[string]any{{"key": "dashboards", "labelKey": "plugins.dashboards.title", "icon": "chart", "order": 50}},
			"adminSections": []map[string]any{{"key": "dashboards-admin", "labelKey": "plugins.dashboards.adminTitle", "icon": "chart"}},
		},
		"mcp":           map[string]any{"url": "/mcp"},
		"jobKinds":      []map[string]any{{"kind": "dashboards.refresh", "timeoutSec": 60, "maxAttempts": 2}},
		"serviceAgents": []string{},
		"lifecycle":     map[string]any{"userData": true},
		"capabilities":  []string{},
	}
}

// Migrate applies the plugin migrations to its own database.
func Migrate(ctx context.Context, dsn string) error {
	if dsn == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	db, err := goose.OpenDBWithDriver("pgx", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		return err
	}
	return goose.UpContext(ctx, db, ".")
}

// Run serves the plugin HTTP API: Manifest, MCP, jobs, lifecycle events and UI.
func Run(ctx context.Context, cfg Config) error {
	if cfg.DatabaseURL == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	r := chi.NewRouter()
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	r.Get("/plugin/manifest", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, cfg.Manifest()) })
	r.Post("/mcp", handleMCP)
	r.Post("/internal/v1/events", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, map[string]any{"ok": true}) })
	r.Post("/internal/v1/jobs/{kind}", func(w http.ResponseWriter, r *http.Request) {
		slog.InfoContext(r.Context(), "dashboard refresh job", "kind", chi.URLParam(r, "kind"))
		writeJSON(w, map[string]any{"result": "ok"})
	})
	r.Get("/state", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]any{"available": true}) })
	srv := &http.Server{Addr: cfg.Addr, Handler: r, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	slog.Info("dashboards plugin listening", "addr", cfg.Addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

// handleMCP serves an empty tool list: the dashboards stub declares no tools yet.
func handleMCP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "parse error"}})
		return
	}
	result := any(nil)
	switch req.Method {
	case "initialize":
		result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{"listChanged": false}}, "serverInfo": map[string]any{"name": "nabu-plugin-dashboards", "version": "0.1.0"}}
	case "tools/list":
		result = map[string]any{"tools": []any{}}
	case "tools/call":
		result = map[string]any{"content": []map[string]string{{"type": "text", "text": "dashboards tools are not implemented yet"}}, "isError": true}
	default:
		writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
		return
	}
	if req.ID == nil {
		req.ID = json.RawMessage(`null`)
	}
	writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}
