package plugin

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type testEnv struct {
	t      *testing.T
	pool   *pgxpool.Pool
	cfg    Config
	server *httptest.Server
	key    ed25519.PrivateKey
	kid    string
}

func testEnvWith(t *testing.T, mutate func(*Config)) *testEnv {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	if err := Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, `TRUNCATE TABLE dashboard_job_runs, dashboard_user_state, dashboard_events`); err != nil {
		t.Fatalf("reset db: %v", err)
	}

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	kid := "test-key"
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
			"kty": "OKP", "crv": "Ed25519", "kid": kid,
			"x": base64.RawURLEncoding.EncodeToString(pub),
		}}})
	}))
	t.Cleanup(jwks.Close)
	cfg := Config{DatabaseURL: dsn, JWKSURL: jwks.URL, Version: "v0.2.0", WebDir: t.TempDir()}
	if mutate != nil {
		mutate(&cfg)
	}
	env := &testEnv{t: t, pool: pool, cfg: cfg, key: priv, kid: kid}
	env.start()
	return env
}

func (e *testEnv) start() {
	e.t.Helper()
	if e.server != nil {
		e.server.Close()
	}
	e.server = httptest.NewServer(NewServer(e.cfg, e.pool).Handler())
	e.t.Cleanup(e.server.Close)
}

func (e *testEnv) sign(claims CoreClaims) string {
	e.t.Helper()
	header, _ := json.Marshal(map[string]any{"alg": "EdDSA", "kid": e.kid, "typ": "JWT"})
	raw, _ := json.Marshal(claims)
	h := base64.RawURLEncoding.EncodeToString(header)
	p := base64.RawURLEncoding.EncodeToString(raw)
	sig := ed25519.Sign(e.key, []byte(h+"."+p))
	return h + "." + p + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (e *testEnv) token(uid uuid.UUID, scope string, aud string) string {
	if aud == "" {
		aud = "nabu:plugin:dashboards"
	}
	if scope == "" {
		scope = "user"
	}
	sub := scope + ":" + uid.String()
	return e.sign(CoreClaims{Sub: sub, Aud: aud, Uid: uid.String(), Exp: time.Now().Add(time.Hour).Unix(), Scope: []string{scope, "plugin:dashboards"}})
}

func (e *testEnv) request(method, path, token string, body any) (int, []byte) {
	e.t.Helper()
	var rdr io.Reader
	if body != nil {
		switch v := body.(type) {
		case string:
			rdr = strings.NewReader(v)
		case []byte:
			rdr = bytes.NewReader(v)
		default:
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
	}
	req, err := http.NewRequest(method, e.server.URL+path, rdr)
	if err != nil {
		e.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func (e *testEnv) json(method, path, token string, body any) (int, map[string]any) {
	e.t.Helper()
	status, raw := e.request(method, path, token, body)
	var out map[string]any
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return status, out
}

// DSH-01: health answers JSON and the manifest is served without a token.
func TestHealthAndManifest(t *testing.T) {
	env := testEnvWith(t, nil)
	status, raw := env.request(http.MethodGet, "/healthz", "", nil)
	if status != http.StatusOK || strings.TrimSpace(string(raw)) != `{"status":"ok"}` {
		t.Fatalf("health: %d %s", status, raw)
	}
	status, m := env.json(http.MethodGet, "/plugin/manifest", "", nil)
	if status != http.StatusOK || m["id"] != "dashboards" {
		t.Fatalf("manifest: %d %+v", status, m)
	}
	if prompt, _ := m["agentPrompt"].(string); !strings.Contains(prompt, "dashboard_visualization_create") {
		t.Fatalf("manifest has no agentPrompt: %+v", m)
	}
}

// DSH2-13: MCP works only with a core-signed token and exposes dashboard tools.
func TestMCPDashboardToolsAndGateways(t *testing.T) {
	env := testEnvWith(t, nil)
	uid := uuid.New()
	tok := env.token(uid, "user", "")

	if status, _ := env.request(http.MethodPost, "/mcp", "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated mcp status %d", status)
	}
	if status, _ := env.request(http.MethodPost, "/mcp", env.token(uid, "user", "nabu:plugin:other"), map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}); status != http.StatusUnauthorized {
		t.Fatalf("wrong audience mcp status %d", status)
	}
	status, out := env.json(http.MethodPost, "/mcp", tok, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{}})
	if status != http.StatusOK {
		t.Fatalf("mcp status %d", status)
	}
	tools := out["result"].(map[string]any)["tools"].([]any)
	if len(tools) == 0 {
		t.Fatalf("expected dashboard tools, got %+v", tools)
	}
	foundList := false
	for _, raw := range tools {
		if m, ok := raw.(map[string]any); ok && m["name"] == "dashboard_list" {
			foundList = true
		}
	}
	if !foundList {
		t.Fatalf("dashboard_list is not exposed: %+v", tools)
	}
	status, out = env.json(http.MethodPost, "/mcp", tok, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "initialize", "params": map[string]any{}})
	if status != http.StatusOK || out["result"].(map[string]any)["serverInfo"].(map[string]any)["name"] != "nabu-plugin-dashboards" {
		t.Fatalf("initialize: %d %+v", status, out)
	}
	status, out = env.json(http.MethodPost, "/mcp", tok, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "nope"}})
	if status != http.StatusOK || out["result"].(map[string]any)["isError"] != true {
		t.Fatalf("tools/call: %d %+v", status, out)
	}
	status, out = env.json(http.MethodPost, "/mcp", tok, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": map[string]any{"name": "dashboard_list", "arguments": map[string]any{}}})
	if status != http.StatusOK || out["result"].(map[string]any)["isError"] == true {
		t.Fatalf("dashboard_list: %d %+v", status, out)
	}
}

// DSH-06: the gateway state requires a signed plugin token; access itself is
// enforced by the core gateway.
func TestStateGateway(t *testing.T) {
	env := testEnvWith(t, nil)
	uid := uuid.New()
	if status, _ := env.request(http.MethodGet, "/state", "", nil); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated state status %d", status)
	}
	status, out := env.json(http.MethodGet, "/state", env.token(uid, "user", ""), nil)
	if status != http.StatusOK || out["available"] != true {
		t.Fatalf("state: %d %+v", status, out)
	}
	status, out = env.json(http.MethodGet, "/state", env.token(uid, "admin", ""), nil)
	if status != http.StatusOK || out["available"] != true {
		t.Fatalf("admin state: %d %+v", status, out)
	}
}

// DSH-07, DSH-08: dashboards.refresh validates the lease and kind, records one
// run per runId and returns ok; a retry with the same runId is idempotent.
func TestRefreshJob(t *testing.T) {
	env := testEnvWith(t, nil)
	uid := uuid.New()
	tok := env.token(uuid.Nil, "internal", "")
	jobID := uuid.New()
	runID := uuid.New()
	lease := time.Now().Add(time.Minute).UTC()
	body := map[string]any{
		"jobId": jobID, "runId": runID, "kind": "dashboards.refresh",
		"payload": map[string]any{}, "userId": uid, "leaseUntil": lease,
	}
	status, out := env.json(http.MethodPost, "/internal/v1/jobs/dashboards.refresh", tok, body)
	if status != http.StatusOK || out["result"] != "ok" {
		t.Fatalf("refresh: %d %+v", status, out)
	}
	// Retry with the same runId does not add a second row.
	status, out = env.json(http.MethodPost, "/internal/v1/jobs/dashboards.refresh", tok, body)
	if status != http.StatusOK || out["result"] != "ok" {
		t.Fatalf("retry refresh: %d %+v", status, out)
	}
	var count int
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM dashboard_job_runs WHERE run_id=$1 AND user_id=$2`, runID, uid).Scan(&count); err != nil || count != 1 {
		t.Fatalf("job run rows: %d %v", count, err)
	}
	if status, _ := env.request(http.MethodPost, "/internal/v1/jobs/unknown", tok, body); status != http.StatusNotFound {
		t.Fatalf("unknown kind status %d", status)
	}
	expired := time.Now().Add(-time.Minute).UTC()
	bad := map[string]any{"jobId": jobID, "runId": uuid.New(), "kind": "dashboards.refresh", "leaseUntil": expired}
	if status, _ := env.request(http.MethodPost, "/internal/v1/jobs/dashboards.refresh", tok, bad); status != http.StatusConflict {
		t.Fatalf("expired lease status %d", status)
	}
	noLease := map[string]any{"jobId": jobID, "runId": uuid.New(), "kind": "dashboards.refresh"}
	if status, _ := env.request(http.MethodPost, "/internal/v1/jobs/dashboards.refresh", tok, noLease); status != http.StatusUnprocessableEntity {
		t.Fatalf("missing lease status %d", status)
	}
	status, raw := env.request(http.MethodGet, "/metrics", "", nil)
	if status != http.StatusOK || !strings.Contains(string(raw), `nabu_plugin_dashboards_jobs_total{result="ok"} 1`) ||
		!strings.Contains(string(raw), `nabu_plugin_dashboards_jobs_total{result="error"}`) {
		t.Fatalf("metrics: %d %s", status, raw)
	}
}

// A missing plugin_settings row must not create a new core dispatcher job on
// every loop tick: the plugin adopts one active job, cancels the duplicates and
// stores its id so later ticks do nothing.
func TestEnsureDispatcherJobSinglePersisted(t *testing.T) {
	keepID := uuid.New()
	dupID := uuid.New()
	var mu sync.Mutex
	jobs := []map[string]any{
		{"id": keepID.String(), "kind": "dashboards.refresh", "state": "active", "schedule": "* * * * *"},
		{"id": dupID.String(), "kind": "dashboards.refresh", "state": "active", "schedule": "* * * * *"},
	}
	posts := 0
	var deleted []uuid.UUID
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		const base = "/internal/v1/plugins/dashboards/jobs"
		switch {
		case r.Method == http.MethodGet && r.URL.Path == base:
			_ = json.NewEncoder(w).Encode(map[string]any{"items": jobs})
		case r.Method == http.MethodPost && r.URL.Path == base:
			posts++
			id := uuid.New()
			jobs = append(jobs, map[string]any{"id": id.String(), "kind": "dashboards.refresh", "state": "active", "schedule": "* * * * *"})
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id.String()})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, base+"/"):
			id, err := uuid.Parse(strings.TrimPrefix(r.URL.Path, base+"/"))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, j := range jobs {
				if j["id"] == id.String() {
					for k, v := range body {
						j[k] = v
					}
				}
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, base+"/"):
			id, err := uuid.Parse(strings.TrimPrefix(r.URL.Path, base+"/"))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			deleted = append(deleted, id)
			for i, j := range jobs {
				if j["id"] == id.String() {
					jobs = append(jobs[:i], jobs[i+1:]...)
					break
				}
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(core.Close)

	env := testEnvWith(t, func(c *Config) { c.CoreURL = core.URL; c.Secret = "secret" })
	ctx := context.Background()
	if _, err := env.pool.Exec(ctx, `DELETE FROM plugin_settings WHERE key='dashboards'`); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(env.cfg, env.pool)
	if err := srv.ensureDispatcherJob(ctx); err != nil {
		t.Fatalf("ensure dispatcher: %v", err)
	}
	if posts != 0 {
		t.Fatalf("created %d jobs, want reuse of an existing one", posts)
	}
	if len(deleted) != 1 || deleted[0] != dupID {
		t.Fatalf("deleted jobs: %v, want only duplicate %s", deleted, dupID)
	}
	var raw []byte
	if err := env.pool.QueryRow(ctx, `SELECT value FROM plugin_settings WHERE key='dashboards'`).Scan(&raw); err != nil {
		t.Fatalf("settings row: %v", err)
	}
	var st Settings
	if err := json.Unmarshal(raw, &st); err != nil || st.DispatcherJobID != keepID.String() {
		t.Fatalf("stored dispatcherJobId: %+v (%s)", st, raw)
	}
	// A second tick sees the stored id and does not touch core.
	if err := srv.ensureDispatcherJob(ctx); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if posts != 0 || len(deleted) != 1 || len(jobs) != 1 {
		t.Fatalf("second call: posts=%d deleted=%v jobs=%d", posts, deleted, len(jobs))
	}
}

// With no stored id and no active dispatcher job, the plugin creates one and
// saves its id even when the plugin_settings row does not exist yet.
func TestEnsureDispatcherJobCreatesAndPersists(t *testing.T) {
	var mu sync.Mutex
	var jobs []map[string]any
	posts := 0
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		const base = "/internal/v1/plugins/dashboards/jobs"
		switch {
		case r.Method == http.MethodGet && r.URL.Path == base:
			_ = json.NewEncoder(w).Encode(map[string]any{"items": jobs})
		case r.Method == http.MethodPost && r.URL.Path == base:
			posts++
			id := uuid.New()
			jobs = append(jobs, map[string]any{"id": id.String(), "kind": "dashboards.refresh", "state": "active", "schedule": "* * * * *"})
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id.String()})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, base+"/"):
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(core.Close)

	env := testEnvWith(t, func(c *Config) { c.CoreURL = core.URL; c.Secret = "secret" })
	ctx := context.Background()
	if _, err := env.pool.Exec(ctx, `DELETE FROM plugin_settings WHERE key='dashboards'`); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(env.cfg, env.pool)
	if err := srv.ensureDispatcherJob(ctx); err != nil {
		t.Fatalf("ensure dispatcher: %v", err)
	}
	if err := srv.ensureDispatcherJob(ctx); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if posts != 1 {
		t.Fatalf("posted %d jobs, want one", posts)
	}
	var raw []byte
	if err := env.pool.QueryRow(ctx, `SELECT value FROM plugin_settings WHERE key='dashboards'`).Scan(&raw); err != nil {
		t.Fatalf("settings row: %v", err)
	}
	var st Settings
	if err := json.Unmarshal(raw, &st); err != nil || len(jobs) != 1 || st.DispatcherJobID != jobs[0]["id"] {
		t.Fatalf("stored settings %+v, jobs %v", st, jobs)
	}
}

// DSH-02: disabling or restarting the plugin keeps its data; the schema and
// rows survive a new server instance and an idempotent migration run.
func TestDataSurvivesRestartAndDisable(t *testing.T) {
	env := testEnvWith(t, nil)
	uid := uuid.New()
	tok := env.token(uuid.Nil, "internal", "")
	runID := uuid.New()
	body := map[string]any{"jobId": uuid.New(), "runId": runID, "kind": "dashboards.refresh",
		"userId": uid, "leaseUntil": time.Now().Add(time.Minute).UTC()}
	if status, _ := env.request(http.MethodPost, "/internal/v1/jobs/dashboards.refresh", tok, body); status != http.StatusOK {
		t.Fatalf("refresh status %d", status)
	}
	// A restart serves the same database; migrate is idempotent.
	if err := Migrate(context.Background(), env.cfg.DatabaseURL); err != nil && env.cfg.DatabaseURL != "" {
		t.Fatalf("second migrate: %v", err)
	}
	env.start()
	var meta int
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM dashboard_meta`).Scan(&meta); err != nil || meta != 1 {
		t.Fatalf("dashboard_meta rows: %d %v", meta, err)
	}
	var jobs int
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM dashboard_job_runs WHERE run_id=$1`, runID).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("job rows after restart: %d %v", jobs, err)
	}
	// A disabled plugin is paused by core; the plugin itself does not delete
	// anything when it is unreachable or restarted.
	if status, _ := env.request(http.MethodPost, "/internal/v1/jobs/dashboards.refresh",
		env.token(uuid.Nil, "internal", ""), map[string]any{"jobId": uuid.New(), "runId": uuid.New(),
			"kind": "dashboards.refresh", "leaseUntil": time.Now().Add(time.Minute).UTC()}); status != http.StatusOK {
		t.Fatalf("refresh after restart status %d", status)
	}
}

// DSH-09: archive and restore keep the user's records; user.purged deletes
// them; repeated events are idempotent and unknown events are rejected.
func TestLifecycleEvents(t *testing.T) {
	env := testEnvWith(t, nil)
	uid := uuid.New()
	internal := env.token(uuid.Nil, "internal", "")
	runID := uuid.New()
	if status, _ := env.request(http.MethodPost, "/internal/v1/jobs/dashboards.refresh", internal, map[string]any{
		"jobId": uuid.New(), "runId": runID, "kind": "dashboards.refresh",
		"userId": uid, "leaseUntil": time.Now().Add(time.Minute).UTC(),
	}); status != http.StatusOK {
		t.Fatalf("refresh status %d", status)
	}
	event := func(id, typ string) (int, map[string]any) {
		return env.json(http.MethodPost, "/internal/v1/events", internal, map[string]any{
			"eventId": id, "type": typ, "userId": uid, "at": time.Now().UTC(),
		})
	}
	if status, out := event("e-archive", "user.archived"); status != http.StatusOK || out["ok"] != true {
		t.Fatalf("archive: %d %+v", status, out)
	}
	// Duplicate archive event is a no-op success.
	if status, _ := event("e-archive", "user.archived"); status != http.StatusOK {
		t.Fatalf("duplicate archive status %d", status)
	}
	var archived bool
	if err := env.pool.QueryRow(context.Background(), `SELECT archived_at IS NOT NULL FROM dashboard_user_state WHERE user_id=$1`, uid).Scan(&archived); err != nil || !archived {
		t.Fatalf("archived state: %v %v", archived, err)
	}
	var jobs int
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM dashboard_job_runs WHERE user_id=$1`, uid).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("data kept on archive: %d %v", jobs, err)
	}
	if status, _ := event("e-restore", "user.restored"); status != http.StatusOK {
		t.Fatalf("restore status %d", status)
	}
	if err := env.pool.QueryRow(context.Background(), `SELECT archived_at IS NULL FROM dashboard_user_state WHERE user_id=$1`, uid).Scan(&archived); err != nil || !archived {
		t.Fatalf("restored state: %v %v", archived, err)
	}
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM dashboard_job_runs WHERE user_id=$1`, uid).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("data kept on restore: %d %v", jobs, err)
	}
	// Non-purge lifecycle events are accepted without deleting data.
	for _, typ := range []string{"access.changed", "plugin.disabled", "plugin.enabled"} {
		if status, _ := event("e-"+typ, typ); status != http.StatusOK {
			t.Fatalf("%s status %d", typ, status)
		}
	}
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM dashboard_job_runs WHERE user_id=$1`, uid).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("data kept on non-purge events: %d %v", jobs, err)
	}
	if status, _ := event("e-purge", "user.purged"); status != http.StatusOK {
		t.Fatalf("purge status %d", status)
	}
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM dashboard_job_runs WHERE user_id=$1`, uid).Scan(&jobs); err != nil || jobs != 0 {
		t.Fatalf("job data after purge: %d %v", jobs, err)
	}
	var states int
	if err := env.pool.QueryRow(context.Background(), `SELECT count(*) FROM dashboard_user_state WHERE user_id=$1`, uid).Scan(&states); err != nil || states != 0 {
		t.Fatalf("state after purge: %d %v", states, err)
	}
	if status, _ := event("e-purge", "user.purged"); status != http.StatusOK {
		t.Fatalf("duplicate purge status %d", status)
	}
	if status, _ := event("e-bad", "user.unknown"); status != http.StatusUnprocessableEntity {
		t.Fatalf("unknown event status %d", status)
	}
	if status, _ := env.request(http.MethodPost, "/internal/v1/events", internal, map[string]any{"eventId": "e-x", "type": "user.archived"}); status != http.StatusUnprocessableEntity {
		t.Fatalf("missing user status %d", status)
	}
}

// DSH2-58: dashboards-updater runs and weekly counters are served to the core
// administration from dashboard_refresh_jobs.
func TestServiceAgentRunsAndStats(t *testing.T) {
	env := testEnvWith(t, nil)
	uid := uuid.New()
	tok := env.token(uuid.Nil, "internal", "")
	jobID := uuid.New()
	coreRun := uuid.New()
	started := time.Now().Add(-time.Minute).UTC()
	finished := time.Now().UTC()
	if _, err := env.pool.Exec(context.Background(), `INSERT INTO dashboard_refresh_jobs
		(id, owner_id, kind, state, core_run_id, started_at, finished_at) VALUES ($1,$2,'dashboard','done',$3,$4,$5)`,
		jobID, uid, coreRun, started, finished); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = env.pool.Exec(context.Background(), `DELETE FROM dashboard_refresh_jobs WHERE id=$1`, jobID)
	})
	status, out := env.json(http.MethodGet, "/internal/v1/service-agent-runs/dashboards-updater?limit=20", tok, nil)
	if status != http.StatusOK {
		t.Fatalf("service agent runs status %d: %+v", status, out)
	}
	items, _ := out["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("service agent runs items: %+v", out)
	}
	item, _ := items[0].(map[string]any)
	if item["id"] != coreRun.String() || item["status"] != "succeeded" || item["agent"] != "dashboards-updater" {
		t.Fatalf("service agent run: %+v", item)
	}
	status, stats := env.json(http.MethodGet, "/internal/v1/service-agent-stats/dashboards-updater", tok, nil)
	if status != http.StatusOK || stats["runsWeek"].(float64) != 1 || stats["failedWeek"].(float64) != 0 {
		t.Fatalf("service agent stats: %d %+v", status, stats)
	}
	if status, _ := env.request(http.MethodGet, "/internal/v1/service-agent-runs/unknown", tok, nil); status != http.StatusNotFound {
		t.Fatalf("unknown service agent status %d", status)
	}
	if status, _ := env.request(http.MethodGet, "/internal/v1/service-agent-runs/dashboards-updater", env.token(uid, "user", ""), nil); status != http.StatusForbidden {
		t.Fatalf("user token status %d", status)
	}
}

// FTR.NAB.DSH-0002 R2: a new visualization goes below the existing ones at
// x=0 and a dashboard refresh marks visualizations generating without dropping
// their data.
func TestCreateVisualizationLayoutAndDashboardRefreshStatus(t *testing.T) {
	env := testEnvWith(t, nil)
	ctx := context.Background()
	uid := uuid.New()
	dashboardID := uuid.New()
	t.Cleanup(func() {
		_, _ = env.pool.Exec(ctx, `DELETE FROM dashboard_refresh_jobs WHERE owner_id=$1`, uid)
		_, _ = env.pool.Exec(ctx, `DELETE FROM visualizations WHERE owner_id=$1`, uid)
		_, _ = env.pool.Exec(ctx, `DELETE FROM dashboards WHERE owner_id=$1`, uid)
	})
	if _, err := env.pool.Exec(ctx, `INSERT INTO dashboards (id, owner_id, title) VALUES ($1,$2,'Layout')`, dashboardID, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO visualizations (owner_id, dashboard_id, title, chart_type, spec, data_contract, data_prompt, data, data_status, layout_x, layout_y, layout_w, layout_h)
		VALUES ($1,$2,'A','bar','{}','{}','', '{"labels":["x"],"series":[{"name":"s","values":[1]}]}', 'ready', 0, 0, 6, 4),
		       ($1,$2,'B','bar','{}','{}','', NULL, 'ready', 6, 2, 6, 4)`, uid, dashboardID); err != nil {
		t.Fatal(err)
	}
	s := NewServer(env.cfg, env.pool)
	contract := json.RawMessage(`{"type":"object","required":["labels","series"],"properties":{"labels":{"type":"array"},"series":{"type":"array"}}}`)
	created, err := s.createVisualization(ctx, uid, struct {
		Title        string
		ChartType    string
		Spec         json.RawMessage
		DataContract json.RawMessage
		DataPrompt   string
		DashboardID  *uuid.UUID
	}{Title: "C", ChartType: "bar", Spec: json.RawMessage(`{}`), DataContract: contract, DataPrompt: "p", DashboardID: &dashboardID})
	if err != nil {
		t.Fatal(err)
	}
	if created.Layout.X != 0 || created.Layout.Y != 6 || created.Layout.W != 6 || created.Layout.H != 4 {
		t.Fatalf("new visualization layout = %+v, want x=0 y=6 w=6 h=4", created.Layout)
	}
	var ay, by int
	_ = env.pool.QueryRow(ctx, `SELECT layout_y FROM visualizations WHERE dashboard_id=$1 AND title='A'`, dashboardID).Scan(&ay)
	_ = env.pool.QueryRow(ctx, `SELECT layout_y FROM visualizations WHERE dashboard_id=$1 AND title='B'`, dashboardID).Scan(&by)
	if ay != 0 || by != 2 {
		t.Fatalf("existing layouts changed: A.y=%d B.y=%d", ay, by)
	}
	if err := s.enqueueDashboard(uid, dashboardID); err != nil {
		t.Fatal(err)
	}
	var dataStatus string
	var hasData bool
	if err := env.pool.QueryRow(ctx, `SELECT data_status, data IS NOT NULL FROM visualizations WHERE dashboard_id=$1 AND title='A'`, dashboardID).Scan(&dataStatus, &hasData); err != nil {
		t.Fatal(err)
	}
	if dataStatus != "generating" || !hasData {
		t.Fatalf("after enqueue: status=%q hasData=%v, want generating with data kept", dataStatus, hasData)
	}
	if status, errText := s.dashboardStatus(ctx, dashboardID); status != "ok" || errText != "" {
		t.Fatalf("dashboard status while generating = %q (%q), want ok without error", status, errText)
	}
}

// A successful background dashboard refresh is counted as a dashboard update,
// not as a chart generation, in the admin statistics.
func TestUpdaterRefreshRunStats(t *testing.T) {
	env := testEnvWith(t, nil)
	ctx := context.Background()
	uid := uuid.New()
	dashID := uuid.New()
	vizID := uuid.New()
	jobID := uuid.New()
	t.Cleanup(func() {
		_, _ = env.pool.Exec(ctx, `DELETE FROM dashboard_refresh_runs WHERE owner_id=$1`, uid)
		_, _ = env.pool.Exec(ctx, `DELETE FROM dashboard_refresh_jobs WHERE owner_id=$1`, uid)
		_, _ = env.pool.Exec(ctx, `DELETE FROM visualizations WHERE owner_id=$1`, uid)
		_, _ = env.pool.Exec(ctx, `DELETE FROM dashboards WHERE owner_id=$1`, uid)
	})
	contract := `{"type":"object","required":["labels","series"],"properties":{"labels":{"type":"array","items":{"type":"string"}},"series":{"type":"array","items":{"type":"object","required":["values"],"properties":{"name":{"type":"string"},"values":{"type":"array","items":{"type":"number"}}}}}}}`
	if _, err := env.pool.Exec(ctx, `INSERT INTO dashboards (id, owner_id, title) VALUES ($1,$2,'Stats')`, dashID, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO visualizations
		(id, owner_id, dashboard_id, title, chart_type, spec, data_contract, data_prompt, data_status)
		VALUES ($1,$2,$3,'A','bar','{}',$4,'p','generating')`, vizID, uid, dashID, contract); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO dashboard_refresh_jobs
		(id, owner_id, dashboard_id, kind, state, started_at) VALUES ($1,$2,$3,'dashboard','running',now())`,
		jobID, uid, dashID); err != nil {
		t.Fatal(err)
	}
	admin := env.token(uuid.Nil, "admin", "")
	month := time.Now().UTC().Format("2006-01")
	code, before := env.json(http.MethodGet, "/stats?month="+month, admin, nil)
	if code != http.StatusOK {
		t.Fatalf("stats before status %d: %+v", code, before)
	}
	beforeKPI := before["kpis"].(map[string]any)
	s := NewServer(env.cfg, env.pool)
	raw := json.RawMessage(`{"visualizationId":"` + vizID.String() + `","data":{"labels":["A"],"series":[{"name":"S","values":[1]}]}}`)
	if text, isErr := s.saveUpdaterData(ctx, uid, raw); isErr {
		t.Fatalf("saveUpdaterData: %s", text)
	}
	var kind, status string
	var jobRef *uuid.UUID
	if err := env.pool.QueryRow(ctx, `SELECT kind, status, job_run_id FROM dashboard_refresh_runs WHERE visualization_id=$1`, vizID).Scan(&kind, &status, &jobRef); err != nil {
		t.Fatal(err)
	}
	if kind != "dashboard_refresh" || status != "ok" || jobRef == nil || *jobRef != jobID {
		t.Fatalf("refresh run: kind=%q status=%q job=%v, want dashboard_refresh ok %s", kind, status, jobRef, jobID)
	}
	code, stats := env.json(http.MethodGet, "/stats?month="+month, admin, nil)
	if code != http.StatusOK {
		t.Fatalf("stats status %d: %+v", code, stats)
	}
	kpis := stats["kpis"].(map[string]any)
	if kpis["dashboardRuns"].(float64)-beforeKPI["dashboardRuns"].(float64) != 1 ||
		kpis["okRuns"].(float64)-beforeKPI["okRuns"].(float64) != 1 ||
		kpis["chartGenerations"].(float64)-beforeKPI["chartGenerations"].(float64) != 0 {
		t.Fatalf("stats kpis before=%+v after=%+v", beforeKPI, kpis)
	}
	items, _ := stats["items"].([]any)
	found := false
	for _, raw := range items {
		it, _ := raw.(map[string]any)
		if it["userId"] == uid.String() {
			found = true
			if it["dashboardRuns"].(float64) != 1 || it["okRuns"].(float64) != 1 || it["chartGenerations"].(float64) != 0 {
				t.Fatalf("stats item: %+v", it)
			}
		}
	}
	if !found {
		t.Fatalf("user %s missing from stats: %+v", uid, items)
	}
}

// A stored dispatcher job that fell into error is reactivated in core and its
// schedule is kept; the next tick does not patch it again (FTR.NAB.DSH-0001 R4).
func TestEnsureDispatcherJobReactivatesError(t *testing.T) {
	jobID := uuid.New()
	var mu sync.Mutex
	jobs := []map[string]any{
		{"id": jobID.String(), "kind": "dashboards.refresh", "state": "error", "schedule": "* * * * *"},
	}
	patches := 0
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		const base = "/internal/v1/plugins/dashboards/jobs"
		switch {
		case r.Method == http.MethodGet && r.URL.Path == base:
			_ = json.NewEncoder(w).Encode(map[string]any{"items": jobs})
		case r.Method == http.MethodPatch && r.URL.Path == base+"/"+jobID.String():
			patches++
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			for k, v := range body {
				jobs[0][k] = v
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(core.Close)

	env := testEnvWith(t, func(c *Config) { c.CoreURL = core.URL; c.Secret = "secret" })
	ctx := context.Background()
	if _, err := env.pool.Exec(ctx, `DELETE FROM plugin_settings WHERE key='dashboards'`); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(env.cfg, env.pool)
	if err := srv.storeDispatcherJobID(ctx, jobID); err != nil {
		t.Fatal(err)
	}
	if err := srv.ensureDispatcherJob(ctx); err != nil {
		t.Fatalf("ensure dispatcher: %v", err)
	}
	if err := srv.ensureDispatcherJob(ctx); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if patches != 1 || jobs[0]["state"] != "active" {
		t.Fatalf("patches=%d job=%v", patches, jobs[0])
	}
}

// A dispatch tick that overlaps another pass returns at once without touching
// the database (FTR.NAB.DSH-0001 R4).
func TestDispatchDueSingleFlight(t *testing.T) {
	srv := NewServer(Config{}, nil)
	srv.dispatchMu.Lock()
	defer srv.dispatchMu.Unlock()
	if err := srv.dispatchDue(context.Background()); err != nil {
		t.Fatalf("overlapping dispatch: %v", err)
	}
}
