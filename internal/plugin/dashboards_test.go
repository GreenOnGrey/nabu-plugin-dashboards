package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// DSH2-14, DSH2-15: contracts are JSON Schema and semantic limits reject bad payloads.
func TestValidateContractAndData(t *testing.T) {
	schema := json.RawMessage(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["labels","series"],"properties":{"labels":{"type":"array","items":{"type":"string"}},"series":{"type":"array","items":{"type":"object","required":["values"],"properties":{"values":{"type":"array","items":{"type":"number"}}}}}}}`)
	if err := validateContract(schema); err != nil {
		t.Fatalf("valid contract rejected: %v", err)
	}
	if err := validateContract(json.RawMessage(`{"type":`)); err == nil {
		t.Fatal("invalid contract accepted")
	}
	good := json.RawMessage(`{"labels":["a","b"],"series":[{"values":[1,2]}]}`)
	if err := validateData(schema, good); err != nil {
		t.Fatalf("valid data rejected: %v", err)
	}
	if err := validateData(schema, json.RawMessage(`{"labels":["a"],"series":[{"values":[1,2]}]}`)); err == nil {
		t.Fatal("length mismatch accepted")
	}
	if err := validateData(schema, json.RawMessage(`{"labels":["a"],"series":[{"values":["x"]}]}`)); err == nil {
		t.Fatal("type mismatch accepted")
	}
	if err := validateData(schema, json.RawMessage(`{"labels":[],"series":[]}`)); err != nil {
		t.Fatalf("valid empty data rejected: %v", err)
	}
}

// DSH2-17: fenced JSON from the agent is extracted without prose.
func TestExtractJSON(t *testing.T) {
	if got := string(extractJSON("Here is the chart:\n```json\n{\"labels\":[\"a\"]}\n```\n")); got != `{"labels":["a"]}` {
		t.Fatalf("extractJSON = %q", got)
	}
}

// DSH2-45: waterfall data separates the final total from signed deltas.
func TestWaterfallDataAndPrompt(t *testing.T) {
	valid := map[string]any{
		"labels":     []any{"Base", "Volume", "Costs"},
		"series":     []any{map[string]any{"name": "Factors", "values": []any{100.0, 24.0, -18.0}}},
		"total":      106.0,
		"totalLabel": "Total",
	}
	if err := validateDatavizData("waterfall", valid); err != nil {
		t.Fatalf("valid waterfall rejected: %v", err)
	}
	withoutTotal := map[string]any{
		"labels": []any{"Base", "Volume", "Costs"},
		"series": []any{map[string]any{"values": []any{100.0, 24.0, -18.0}}},
	}
	if err := validateDatavizData("waterfall", withoutTotal); err != nil {
		t.Fatalf("waterfall without total rejected: %v", err)
	}
	if err := validateDatavizData("waterfall", map[string]any{
		"labels": []any{"Base"}, "series": []any{map[string]any{"values": []any{100.0}}}, "total": "106",
	}); err == nil {
		t.Fatal("non-numeric waterfall total accepted")
	}
	if err := validateDatavizData("waterfall", map[string]any{
		"labels": []any{"Base"}, "series": []any{map[string]any{"values": []any{100.0}}}, "totalLabel": 106.0,
	}); err == nil {
		t.Fatal("non-string waterfall totalLabel accepted")
	}
	hint := dataShapeHint("waterfall")
	for _, want := range []string{"starting bar", "signed deltas", `"total":106`, "totalLabel"} {
		if !strings.Contains(hint, want) {
			t.Fatalf("waterfall shape hint missing %q: %s", want, hint)
		}
	}
	if prompt := dataSystemPrompt(); !strings.Contains(prompt, "waterfall") || !strings.Contains(prompt, "top-level total") {
		t.Fatalf("data system prompt does not describe waterfall totals: %s", prompt)
	}
}

// DSH2-22: the daily/weekly minute is deterministic per dashboard and in 03:xx.
func TestCronFor(t *testing.T) {
	id := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	d := Dashboard{ID: id, RefreshInterval: "1d"}
	a := cronFor(d, "UTC")
	b := cronFor(d, "UTC")
	if a != b || !strings.HasSuffix(a, " 3 * * *") {
		t.Fatalf("cron = %q / %q", a, b)
	}
	w := cronFor(Dashboard{ID: id, RefreshInterval: "1w"}, "UTC")
	if !strings.HasSuffix(w, " 3 * * 1") {
		t.Fatalf("weekly cron = %q", w)
	}
	if cronFor(Dashboard{ID: id, RefreshInterval: "1h"}, "UTC") != "0 * * * *" {
		t.Fatal("hourly cron changed")
	}
}

// DSH2-41: admin scope is required by admin routes.
func TestAdminScope(t *testing.T) {
	if !hasAdmin(context.WithValue(context.Background(), claimsKey{}, &CoreClaims{Scope: []string{"admin"}})) {
		t.Fatal("admin scope not recognized")
	}
	if hasAdmin(context.WithValue(context.Background(), claimsKey{}, &CoreClaims{Scope: []string{"user"}})) {
		t.Fatal("user scope treated as admin")
	}
}

// DSH2-38/DSH2-39: read-only tools carry readOnlyHint so the core confirmation
// mechanism holds only mutating/destructive dashboard actions.
func TestDashboardToolAnnotations(t *testing.T) {
	readOnly := map[string]bool{}
	for _, def := range dashboardToolDefs() {
		name, _ := def["name"].(string)
		if ann, ok := def["annotations"].(map[string]any); ok {
			if v, _ := ann["readOnlyHint"].(bool); v {
				readOnly[name] = true
			}
		}
	}
	for _, name := range []string{"dashboard_list", "dashboard_get", "dashboard_data_get"} {
		if !readOnly[name] {
			t.Fatalf("%s must be readOnlyHint=true", name)
		}
	}
	for _, name := range []string{"dashboard_delete", "dashboard_update", "dashboard_visualization_delete", "dashboard_visualization_attach"} {
		if readOnly[name] {
			t.Fatalf("%s must not be readOnlyHint=true", name)
		}
	}
}

// DSH2-36: core usage attributed to the plugin is parsed for admin statistics.
func TestCoreUsage(t *testing.T) {
	day := "2026-12-21"
	uid := uuid.New()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/plugins/dashboards/usage/daily" || r.URL.Query().Get("from") != "2026-12-01" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{
			{"day": day, "userId": uid, "kind": "generation", "calls": 2, "tokensIn": 100, "tokensOut": 50, "costUsd": 0.12},
			{"day": day, "userId": uid, "kind": "chat", "calls": 1, "tokensIn": 30, "tokensOut": 10, "costUsd": 0.03},
		}})
	}))
	defer ts.Close()
	srv := &Server{cfg: Config{CoreURL: ts.URL, Secret: "secret"}}
	rows, err := srv.coreUsage(context.Background(), "2026-12-01", "2026-12-31")
	if err != nil {
		t.Fatalf("coreUsage: %v", err)
	}
	if len(rows) != 2 || rows[0].TokensIn != 100 || rows[0].Kind != "generation" || rows[1].Kind != "chat" || rows[1].CostUsd != 0.03 {
		t.Fatalf("unexpected usage rows: %+v", rows)
	}
}

func TestValidateDatavizDataShapes(t *testing.T) {
	contract := func(props, required []string) json.RawMessage {
		p := map[string]any{}
		for _, name := range props {
			if name == "value" {
				p[name] = map[string]any{"type": "number"}
			} else {
				p[name] = map[string]any{"type": "array"}
			}
		}
		raw, _ := json.Marshal(map[string]any{
			"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object",
			"properties": p, "required": required,
		})
		return raw
	}
	chartContract := contract([]string{"labels", "series"}, []string{"labels", "series"})
	if err := validateData(chartContract, json.RawMessage(`{"data":[{"operator":"A","share":10}]}`), "pie"); err == nil {
		t.Fatal("row-shaped data accepted for pie")
	}
	if err := validateData(chartContract, json.RawMessage(`{}`), "bar"); err == nil {
		t.Fatal("empty object accepted as chart data")
	}
	if err := validateData(chartContract, json.RawMessage(`{"labels":["A","B"],"series":[{"name":"Share","values":[60,40]}]}`), "pie"); err != nil {
		t.Fatalf("valid pie data rejected: %v", err)
	}
	if err := validateData(chartContract, json.RawMessage(`{"labels":[],"series":[]}`), "bar"); err != nil {
		t.Fatalf("empty valid data rejected: %v", err)
	}
	kpiContract := contract([]string{"value"}, []string{"value"})
	if err := validateData(kpiContract, json.RawMessage(`{"value":42}`), "kpi"); err != nil {
		t.Fatalf("valid kpi data rejected: %v", err)
	}
	if err := validateData(kpiContract, json.RawMessage(`{"labels":["A"],"series":[]}`), "kpi"); err == nil {
		t.Fatal("kpi without value accepted")
	}
	if err := validateVisualizationContract("pie", json.RawMessage(`{"type":"object","properties":{"data":{"type":"array"}},"required":["data"]}`)); err == nil {
		t.Fatal("row-shaped contract accepted")
	}
	if err := validateVisualizationContract("pie", chartContract); err != nil {
		t.Fatalf("canonical contract rejected: %v", err)
	}
	if err := validateVisualizationContract("kpi", kpiContract); err != nil {
		t.Fatalf("canonical kpi contract rejected: %v", err)
	}
}
