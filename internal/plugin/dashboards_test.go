package plugin

import (
	"context"
	"encoding/json"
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
