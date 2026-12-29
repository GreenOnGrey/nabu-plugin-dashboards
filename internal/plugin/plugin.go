package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/GreenOnGrey/nabu-plugin-dashboards/migrations"
)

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
			"entry": "/plugins/dashboards/ui/remoteEntry.js", "uiKit": "1.45.0",
			"sections":      []map[string]any{{"key": "dashboards", "labelKey": "nav.dashboards", "icon": "chart", "order": 50}},
			"adminSections": []map[string]any{{"key": "dashboards-admin", "labelKey": "admin.dashboards.title", "icon": "chart"}},
			"cards":         []map[string]any{{"key": "visualization", "export": "./chat-cards"}},
		},
		"mcp":           map[string]any{"url": "/mcp"},
		"jobKinds":      []map[string]any{{"kind": "dashboards.refresh", "timeoutSec": 3900, "maxAttempts": 1}},
		"serviceAgents": []string{"dashboards-updater"},
		"lifecycle":     map[string]any{"userData": true},
		"capabilities":  []string{"models", "mcp"},
		"agentPrompt": "Для любых графиков, диаграмм и визуализаций в чате (включая круговую pie, столбчатую bar, линейную line, KPI и другие dataviz-типы) используй плагин Dashboards: " +
			"вызывай dashboard_visualization_create без dashboardId — визуализация появится живой интерактивной карточкой прямо в этом разговоре. " +
			"Не создавай дашборд (dashboard_create) и не передавай dashboardId, если пользователь прямо и явно не попросил создать дашборд или добавить график на конкретный дашборд. " +
			"Не рисуй статичную картинку или PNG ради графика, если пользователь явно не просит именно файл-картинку.",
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

// Server owns the plugin HTTP routes and the database pool.
type Server struct {
	cfg          Config
	pool         *pgxpool.Pool
	jobsOK       atomic.Int64
	jobsErr      atomic.Int64
	saveAttempts sync.Map // visualization id -> rejected save attempts in the current refresh
	dispatcherMu sync.Mutex
	dispatchMu   sync.Mutex
}

// NewServer builds the plugin server for the given configuration and database.
func NewServer(cfg Config, pool *pgxpool.Pool) *Server {
	return &Server{cfg: cfg, pool: pool}
}

// Handler mounts the plugin HTTP API: manifest, MCP, jobs, lifecycle events,
// gateway stub and UI.
func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"status": "ok"})
	})
	r.Get("/plugin/manifest", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, s.cfg.Manifest())
	})
	r.Get("/metrics", s.MetricsHTTP)
	r.Group(func(r chi.Router) {
		r.Use(authenticate(s.cfg))
		r.Post("/mcp", s.MCPHTTP)
		r.Post("/internal/v1/jobs/{kind}", s.JobHTTP)
		r.Post("/internal/v1/events", s.EventsHTTP)
		r.Get("/internal/v1/service-agent-runs/{name}", s.ServiceAgentRunsHTTP)
		r.Get("/internal/v1/service-agent-stats/{name}", s.ServiceAgentStatsHTTP)
		r.Get("/state", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"available": true})
		})
		s.registerDashboardRoutes(r)
		s.registerAdminRoutes(r)
	})
	if st, err := os.Stat(s.cfg.WebDir); err == nil && st.IsDir() {
		root := http.FileServer(http.Dir(s.cfg.WebDir))
		files := http.StripPrefix("/plugins/dashboards/ui/", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			path := strings.TrimLeft(req.URL.Path, "/")
			if path == "" || path == "remoteEntry.js" || path == "index.html" {
				w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
				w.Header().Set("Pragma", "no-cache")
				w.Header().Set("Expires", "0")
			} else if strings.HasPrefix(path, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			root.ServeHTTP(w, req)
		}))
		r.Handle("/plugins/dashboards/ui/*", files)
	}
	return r
}

// MetricsHTTP serves the Prometheus metrics of the dashboards stub.
func (s *Server) MetricsHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprintf(w, "# HELP nabu_plugin_dashboards_jobs_total Refreshes of the dashboards plugin by result.\n")
	fmt.Fprintf(w, "# TYPE nabu_plugin_dashboards_jobs_total counter\n")
	fmt.Fprintf(w, "nabu_plugin_dashboards_jobs_total{result=\"ok\"} %d\n", s.jobsOK.Load())
	fmt.Fprintf(w, "nabu_plugin_dashboards_jobs_total{result=\"error\"} %d\n", s.jobsErr.Load())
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
	server := NewServer(cfg, pool)
	go server.runDispatcherLoop(ctx)
	srv := &http.Server{Addr: cfg.Addr, Handler: server.Handler(), ReadHeaderTimeout: 10 * time.Second}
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
	writeJSONStatus(w, http.StatusOK, v)
}

func writeRawJSON(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func errJSON(w http.ResponseWriter, status int, code, message string) {
	writeJSONStatus(w, status, map[string]any{"error": map[string]any{"code": code, "message": message}})
}

var _ = strings.TrimSpace
