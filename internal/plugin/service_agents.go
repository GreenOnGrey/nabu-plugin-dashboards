package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// FTR.NAB.DSH-0002: the run log and weekly counters of dashboards-updater for
// the core administration. The core asks the plugin that owns the service agent
// (GET /internal/v1/service-agent-runs/{name} and .../service-agent-stats/{name}).

const dashboardsUpdater = "dashboards-updater"

type serviceAgentRun struct {
	ID             uuid.UUID  `json:"id"`
	Agent          string     `json:"agent"`
	ClientID       uuid.UUID  `json:"clientId"`
	ClientName     string     `json:"clientName"`
	InitiatorEmail *string    `json:"initiator"`
	Status         string     `json:"status"`
	Summary        *string    `json:"summary"`
	ErrorClass     *string    `json:"errorClass"`
	ErrorText      *string    `json:"errorText"`
	StartedAt      time.Time  `json:"startedAt"`
	FinishedAt     *time.Time `json:"finishedAt"`
	Proxies        []string   `json:"proxies"`
}

func serviceAgentStatus(state string) string {
	switch state {
	case "done":
		return "succeeded"
	case "error":
		return "failed"
	case "running":
		return "running"
	default:
		return "queued"
	}
}

// ServiceAgentRunsHTTP serves GET /internal/v1/service-agent-runs/{name}: the
// most recent dashboards-updater runs recorded by dashboard_refresh_jobs.
func (s *Server) ServiceAgentRunsHTTP(w http.ResponseWriter, r *http.Request) {
	if !hasScope(r.Context(), "service") && !hasScope(r.Context(), "internal") {
		writeErr(w, badCode(http.StatusForbidden, "forbidden", "internal plugin token is required"))
		return
	}
	name := chi.URLParam(r, "name")
	if name != dashboardsUpdater {
		writeErr(w, badCode(http.StatusNotFound, "not_found", "unknown service agent"))
		return
	}
	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			writeErr(w, badCode(http.StatusBadRequest, "invalid_limit", "limit must be a positive integer"))
			return
		}
		if n > 100 {
			n = 100
		}
		limit = n
	}
	rows, err := s.pool.Query(r.Context(), `SELECT core_run_id, owner_id, state, error_text,
		COALESCE(started_at, created_at), finished_at
		FROM dashboard_refresh_jobs
		WHERE core_run_id IS NOT NULL
		ORDER BY COALESCE(started_at, created_at) DESC, core_run_id DESC
		LIMIT $1`, limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer rows.Close()
	items := []serviceAgentRun{}
	owners := map[uuid.UUID]bool{}
	ownersByRun := map[uuid.UUID]uuid.UUID{}
	for rows.Next() {
		var run serviceAgentRun
		var coreRun *uuid.UUID
		var owner uuid.UUID
		var state string
		var errText *string
		var started time.Time
		if err := rows.Scan(&coreRun, &owner, &state, &errText, &started, &run.FinishedAt); err != nil {
			writeErr(w, err)
			return
		}
		if coreRun == nil {
			continue
		}
		run.ID = *coreRun
		run.Agent = dashboardsUpdater
		run.ClientName = "plugin:dashboards"
		run.Status = serviceAgentStatus(state)
		run.ErrorText = errText
		if run.Status == "failed" {
			class := "refresh_failed"
			run.ErrorClass = &class
		}
		run.StartedAt = started
		run.Proxies = []string{}
		owners[owner] = true
		ownersByRun[run.ID] = owner
		items = append(items, run)
	}
	if err := rows.Err(); err != nil {
		writeErr(w, err)
		return
	}
	if len(owners) > 0 {
		emails := s.coreUserEmails(r.Context(), owners)
		for i := range items {
			if owner, ok := ownersByRun[items[i].ID]; ok {
				if email := emails[owner.String()]; email != "" {
					e := email
					items[i].InitiatorEmail = &e
				}
			}
		}
	}
	writeJSON(w, map[string]any{"items": items, "nextCursor": nil})
}

// ServiceAgentStatsHTTP serves GET /internal/v1/service-agent-stats/{name}: the
// weekly run counters of dashboards-updater.
func (s *Server) ServiceAgentStatsHTTP(w http.ResponseWriter, r *http.Request) {
	if !hasScope(r.Context(), "service") && !hasScope(r.Context(), "internal") {
		writeErr(w, badCode(http.StatusForbidden, "forbidden", "internal plugin token is required"))
		return
	}
	name := chi.URLParam(r, "name")
	if name != dashboardsUpdater {
		writeErr(w, badCode(http.StatusNotFound, "not_found", "unknown service agent"))
		return
	}
	var runs, failed int
	err := s.pool.QueryRow(r.Context(), `SELECT
		count(*) FILTER (WHERE created_at > now() - interval '7 days'),
		count(*) FILTER (WHERE created_at > now() - interval '7 days' AND state = 'error')
		FROM dashboard_refresh_jobs WHERE core_run_id IS NOT NULL`).Scan(&runs, &failed)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"runsWeek": runs, "failedWeek": failed})
}

// coreUserEmails resolves user emails through the core internal API; a failure
// leaves the runs without an initiator instead of hiding the history.
func (s *Server) coreUserEmails(ctx context.Context, ids map[uuid.UUID]bool) map[string]string {
	out := map[string]string{}
	if len(ids) == 0 || s.cfg.CoreURL == "" || s.cfg.Secret == "" {
		return out
	}
	list := make([]uuid.UUID, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	body, _ := json.Marshal(map[string]any{"userIds": list})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(s.cfg.CoreURL, "/")+"/internal/v1/plugins/dashboards/users/emails", bytes.NewReader(body))
	if err != nil {
		return out
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return out
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return out
	}
	var answer struct {
		Emails map[string]string `json:"emails"`
	}
	if json.NewDecoder(resp.Body).Decode(&answer) == nil && answer.Emails != nil {
		return answer.Emails
	}
	return out
}
