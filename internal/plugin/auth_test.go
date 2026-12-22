package plugin

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// DSH-01, DSH-05: the manifest declares the dashboards sections on the host
// ui-kit, the empty MCP endpoint, the refresh job and user data lifecycle.
func TestManifest(t *testing.T) {
	m := (Config{Version: "v0.2.0"}).Manifest()
	if m["id"] != "dashboards" || m["version"] != "v0.2.0" || m["apiVersion"] != "1" {
		t.Fatalf("manifest identity: %+v", m)
	}
	ui, _ := m["ui"].(map[string]any)
	if ui["entry"] != "/plugins/dashboards/ui/remoteEntry.js" || ui["uiKit"] != "1.42.0" {
		t.Fatalf("ui manifest: %+v", ui)
	}
	sections := ui["sections"].([]map[string]any)
	if len(sections) != 1 || sections[0]["key"] != "dashboards" || sections[0]["labelKey"] != "nav.dashboards" {
		t.Fatalf("user sections: %+v", sections)
	}
	admin := ui["adminSections"].([]map[string]any)
	if len(admin) != 1 || admin[0]["key"] != "dashboards-admin" || admin[0]["labelKey"] != "admin.dashboards.title" {
		t.Fatalf("admin sections: %+v", admin)
	}
	kinds := m["jobKinds"].([]map[string]any)
	if len(kinds) != 1 || kinds[0]["kind"] != "dashboards.refresh" || kinds[0]["timeoutSec"] != 3900 || kinds[0]["maxAttempts"] != 1 {
		t.Fatalf("job kinds: %+v", kinds)
	}
	lifecycle, _ := m["lifecycle"].(map[string]any)
	if lifecycle["userData"] != true {
		t.Fatalf("lifecycle: %+v", lifecycle)
	}
	mcp, _ := m["mcp"].(map[string]any)
	if mcp["url"] != "/mcp" {
		t.Fatalf("mcp: %+v", mcp)
	}
	if agents := m["serviceAgents"].([]string); len(agents) != 1 || agents[0] != "dashboards-updater" {
		t.Fatalf("service agents: %+v", agents)
	}
}

func TestVerifyToken(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	kid := "k1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
			"kty": "OKP", "crv": "Ed25519", "kid": kid, "x": base64.RawURLEncoding.EncodeToString(pub),
		}}})
	}))
	defer srv.Close()
	sign := func(signer ed25519.PrivateKey, claims CoreClaims) string {
		h, _ := json.Marshal(map[string]any{"alg": "EdDSA", "kid": kid})
		p, _ := json.Marshal(claims)
		hs := base64.RawURLEncoding.EncodeToString(h)
		ps := base64.RawURLEncoding.EncodeToString(p)
		sig := ed25519.Sign(signer, []byte(hs+"."+ps))
		return hs + "." + ps + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	cfg := Config{JWKSURL: srv.URL}
	uid := uuid.New()
	valid := CoreClaims{Sub: "user:" + uid.String(), Aud: "nabu:plugin:dashboards", Uid: uid.String(), Exp: time.Now().Add(time.Hour).Unix()}

	tok := sign(priv, valid)
	got, err := verifyToken(context.Background(), cfg, tok)
	if err != nil || got.Uid != uid.String() {
		t.Fatalf("valid token: %+v %v", got, err)
	}
	if _, err := verifyToken(context.Background(), cfg, sign(priv, CoreClaims{Aud: "nabu:plugin:other", Uid: uid.String(), Exp: valid.Exp})); err == nil || !strings.Contains(err.Error(), "audience") {
		t.Fatalf("audience mismatch accepted: %v", err)
	}
	if _, err := verifyToken(context.Background(), cfg, sign(priv, CoreClaims{Aud: valid.Aud, Uid: uid.String(), Exp: time.Now().Add(-time.Minute).Unix()})); err == nil {
		t.Fatal("expired token accepted")
	}
	_, otherPriv, _ := ed25519.GenerateKey(nil)
	if _, err := verifyToken(context.Background(), cfg, sign(otherPriv, valid)); err == nil {
		t.Fatal("bad signature accepted")
	}
	if cfg.JWKS() != srv.URL {
		t.Fatalf("jwks url: %q", cfg.JWKS())
	}
	if got := (Config{PublicAPIURL: "https://nabu-api.example.org/"}).JWKS(); got != "https://nabu-api.example.org/.well-known/jwks.json" {
		t.Fatalf("public jwks url: %q", got)
	}
}
