package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

// FTR.NAB.CMN-0012 R4 (dashboards path): dashboard model generation sends the
// owner's userId to the core model gateway for LiteLLM attribution.
func TestModelChatForwardsUserID(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"text":"{}","model":"m","connectionId":"c","costUsd":0}`))
	}))
	defer srv.Close()
	s := &Server{cfg: Config{CoreURL: srv.URL, Secret: "secret"}}
	uid := uuid.New()
	if _, err := s.modelChat(context.Background(), &ModelChoice{ConnectionID: "c", Model: "m"}, uid, "sys", "user", true); err != nil {
		t.Fatal(err)
	}
	if got["userId"] != uid.String() {
		t.Fatalf("userId not sent: %+v", got)
	}
}
