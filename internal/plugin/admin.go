package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// FTR.NAB.DSH-0002: admin settings and usage statistics of the dashboards plugin.

func (s *Server) registerAdminRoutes(r chi.Router) {
	requireAdmin := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !hasAdmin(r.Context()) {
				writeErr(w, badCode(http.StatusForbidden, "forbidden", "administrator role is required"))
				return
			}
			next(w, r)
		}
	}
	r.Get("/settings", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		st, err := s.settings(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, st)
	}))
	r.Patch("/settings", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		st, err := s.settings(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, badCode(http.StatusBadRequest, "invalid_json", "invalid JSON body"))
			return
		}
		if raw, ok := body["defaultModel"]; ok {
			if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				st.DefaultModel = nil
			} else {
				var m ModelChoice
				if json.Unmarshal(raw, &m) != nil || strings.TrimSpace(m.ConnectionID) == "" || strings.TrimSpace(m.Model) == "" {
					writeErr(w, badCode(http.StatusUnprocessableEntity, "invalid_model", "defaultModel needs connectionId and model"))
					return
				}
				if _, err := uuid.Parse(m.ConnectionID); err != nil {
					writeErr(w, badCode(http.StatusUnprocessableEntity, "invalid_model", "connectionId must be a UUID"))
					return
				}
				st.DefaultModel = &m
			}
		}
		if raw, ok := body["availableIntervals"]; ok {
			var list []string
			if json.Unmarshal(raw, &list) != nil || len(list) == 0 {
				writeErr(w, badCode(http.StatusUnprocessableEntity, "invalid_interval", "at least one interval is required"))
				return
			}
			seen := map[string]bool{}
			clean := []string{}
			for _, iv := range allIntervals {
				for _, got := range list {
					if got == iv && !seen[iv] {
						seen[iv] = true
						clean = append(clean, iv)
					}
				}
			}
			if len(clean) == 0 {
				writeErr(w, badCode(http.StatusUnprocessableEntity, "invalid_interval", "unknown interval"))
				return
			}
			st.AvailableIntervals = clean
			if !contains(clean, st.DefaultInterval) {
				st.DefaultInterval = clean[0]
			}
		}
		if raw, ok := body["defaultInterval"]; ok {
			var iv string
			if json.Unmarshal(raw, &iv) != nil || !contains(st.AvailableIntervals, iv) {
				writeErr(w, badCode(http.StatusUnprocessableEntity, "invalid_interval", "defaultInterval must be available"))
				return
			}
			st.DefaultInterval = iv
		}
		if raw, ok := body["thinkingOff"]; ok {
			if json.Unmarshal(raw, &st.ThinkingOff) != nil {
				writeErr(w, badCode(http.StatusUnprocessableEntity, "invalid_thinking_off", "thinkingOff must be boolean"))
				return
			}
		}
		if raw, ok := body["parallelDashboards"]; ok {
			var n int
			if json.Unmarshal(raw, &n) != nil || n < 1 || n > 100 {
				writeErr(w, badCode(http.StatusUnprocessableEntity, "invalid_parallel", "parallelDashboards is between 1 and 100"))
				return
			}
			st.ParallelDashboards = n
		}
		if raw, ok := body["dashboardTimeoutMinutes"]; ok {
			var n int
			if json.Unmarshal(raw, &n) != nil || n < 1 || n > 60 {
				writeErr(w, badCode(http.StatusUnprocessableEntity, "invalid_timeout", "dashboardTimeoutMinutes is between 1 and 60"))
				return
			}
			st.DashboardTimeoutMinutes = n
		}
		if st.DefaultModel == nil {
			writeErr(w, badCode(http.StatusUnprocessableEntity, "invalid_model", "defaultModel is required"))
			return
		}
		if err := s.syncUpdaterAgent(r.Context(), st); err != nil {
			writeErr(w, err)
			return
		}
		if err := s.saveSettings(r.Context(), st); err != nil {
			writeErr(w, err)
			return
		}
		// Reschedule dashboards whose interval is no longer available.
		rows, err := s.pool.Query(r.Context(), `SELECT id, owner_id FROM dashboards WHERE refresh_interval <> ALL($1)`, st.AvailableIntervals)
		if err == nil {
			type changed struct{ id, owner uuid.UUID }
			var list []changed
			for rows.Next() {
				var c changed
				if rows.Scan(&c.id, &c.owner) == nil {
					list = append(list, c)
				}
			}
			rows.Close()
			for _, c := range list {
				_, _ = s.pool.Exec(r.Context(), `UPDATE dashboards SET refresh_interval=$2, updated_at=now() WHERE id=$1`, c.id, st.DefaultInterval)
				if d, _, _, err := s.getDashboard(r.Context(), c.owner, c.id); err == nil {
					_ = s.rescheduleDashboard(r.Context(), *d)
				}
			}
		}
		writeJSON(w, st)
	}))
	r.Get("/stats", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		month := time.Now().UTC().Format("2006-01")
		if raw := r.URL.Query().Get("month"); raw != "" {
			if _, err := time.Parse("2006-01", raw); err != nil {
				writeErr(w, badCode(http.StatusBadRequest, "invalid_month", "month is YYYY-MM"))
				return
			}
			month = raw
		}
		first, _ := time.Parse("2006-01", month)
		next := first.AddDate(0, 1, 0)
		ctx := r.Context()
		// Per-user counters.
		dashCount := map[uuid.UUID]int{}
		if rows, err := s.pool.Query(ctx, `SELECT owner_id, count(*) FROM dashboards GROUP BY owner_id`); err == nil {
			for rows.Next() {
				var id uuid.UUID
				var n int
				if rows.Scan(&id, &n) == nil {
					dashCount[id] = n
				}
			}
			rows.Close()
		}
		byUser := map[uuid.UUID]*statAgg{}
		byDay := map[string]*statAgg{}
		getUser := func(id uuid.UUID) *statAgg {
			a := byUser[id]
			if a == nil {
				a = &statAgg{user: id}
				byUser[id] = a
			}
			return a
		}
		rows, err := s.pool.Query(ctx, `SELECT owner_id, kind, status, attempt,
			COALESCE(tokens_in,0), COALESCE(tokens_out,0), COALESCE(cost_usd,0), started_at::date::text, started_at
			FROM dashboard_refresh_runs WHERE started_at >= $1 AND started_at < $2 ORDER BY dashboard_refresh_runs.started_at`, first, next)
		if err != nil {
			writeErr(w, err)
			return
		}
		var kUsers, kDash, kRuns, kOk, kFailed, kGen, kTokensIn, kTokensOut int
		var kCost float64
		seenUsers := map[uuid.UUID]bool{}
		for rows.Next() {
			var uid uuid.UUID
			var kind, status, day string
			var attempt, tin, tout int
			var cost float64
			var at time.Time
			if err := rows.Scan(&uid, &kind, &status, &attempt, &tin, &tout, &cost, &day, &at); err != nil {
				rows.Close()
				writeErr(w, err)
				return
			}
			a := getUser(uid)
			d := byDay[day]
			if d == nil {
				d = &statAgg{}
				byDay[day] = d
			}
			seenUsers[uid] = true
			if kind == "chat" {
				a.costChat += cost
				d.costChat += cost
			} else if kind == "generation" || kind == "manual_visualization" {
				a.generation++
				d.generation++
				kGen++
			} else {
				a.runs++
				d.runs++
				kRuns++
				if status == "ok" || status == "stale" {
					a.ok++
					d.ok++
					kOk++
				} else if status == "failed" {
					a.failed++
					d.failed++
					kFailed++
				}
			}
			a.tokensIn += tin
			a.tokensOut += tout
			a.cost += cost
			d.tokensIn += tin
			d.tokensOut += tout
			d.cost += cost
			kTokensIn += tin
			kTokensOut += tout
			kCost += cost
			if a.last == nil || at.After(*a.last) {
				t := at
				a.last = &t
			}
		}
		rows.Close()
		kUsers = len(seenUsers)
		for _, n := range dashCount {
			kDash += n
		}
		// FTR.NAB.DSH-0002 R16: merge usage attributed to the plugin in the core
		// ledger (personal agent generation and dashboard chat).
		if usage, uerr := s.coreUsage(ctx, first.Format("2006-01-02"), next.Format("2006-01-02")); uerr == nil {
			for _, u := range usage {
				a := getUser(u.UserID)
				d := byDay[u.Day]
				if d == nil {
					d = &statAgg{}
					byDay[u.Day] = d
				}
				seenUsers[u.UserID] = true
				a.tokensIn += int(u.TokensIn)
				a.tokensOut += int(u.TokensOut)
				a.cost += u.CostUsd
				d.tokensIn += int(u.TokensIn)
				d.tokensOut += int(u.TokensOut)
				d.cost += u.CostUsd
				if u.Kind == "chat" {
					a.costChat += u.CostUsd
					d.costChat += u.CostUsd
				}
				kTokensIn += int(u.TokensIn)
				kTokensOut += int(u.TokensOut)
				kCost += u.CostUsd
			}
			kUsers = len(seenUsers)
		}
		emails := s.fetchEmails(ctx, byUser)
		items := []map[string]any{}
		for uid, a := range byUser {
			email := emails[uid.String()]
			if email == "" {
				email = uid.String()
			}
			items = append(items, map[string]any{
				"userId": uid, "email": email, "dashboards": dashCount[uid],
				"dashboardRuns": a.runs, "okRuns": a.ok, "failedRuns": a.failed, "chartGenerations": a.generation,
				"tokensIn": a.tokensIn, "tokensOut": a.tokensOut,
				"costRefreshUsd": a.cost - a.costChat, "costChatUsd": a.costChat, "costUsd": a.cost,
				"lastRefreshAt": a.last,
			})
		}
		days := []map[string]any{}
		for i := 0; i < int(next.Sub(first).Hours()/24); i++ {
			day := first.AddDate(0, 0, i).Format("2006-01-02")
			d := byDay[day]
			if d == nil {
				days = append(days, map[string]any{"day": day, "costRefreshUsd": 0, "costChatUsd": 0, "tokensIn": 0, "tokensOut": 0})
				continue
			}
			days = append(days, map[string]any{"day": day, "costRefreshUsd": d.cost - d.costChat, "costChatUsd": d.costChat, "tokensIn": d.tokensIn, "tokensOut": d.tokensOut})
		}
		writeJSON(w, map[string]any{
			"month": month,
			"kpis": map[string]any{
				"users": kUsers, "dashboards": kDash, "dashboardRuns": kRuns, "okRuns": kOk, "failedRuns": kFailed,
				"chartGenerations": kGen, "tokensIn": kTokensIn, "tokensOut": kTokensOut, "costUsd": kCost,
			},
			"days": days, "items": items,
		})
	}))
}

func (s *Server) fetchEmails(ctx context.Context, byUser map[uuid.UUID]*statAgg) map[string]string {
	out := map[string]string{}
	if len(byUser) == 0 || s.cfg.CoreURL == "" || s.cfg.Secret == "" {
		return out
	}
	ids := make([]string, 0, len(byUser))
	for id := range byUser {
		ids = append(ids, id.String())
	}
	body, _ := json.Marshal(map[string]any{"userIds": ids})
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

type coreUsageRow struct {
	Day       string    `json:"day"`
	UserID    uuid.UUID `json:"userId"`
	Kind      string    `json:"kind"`
	Calls     int       `json:"calls"`
	TokensIn  int64     `json:"tokensIn"`
	TokensOut int64     `json:"tokensOut"`
	CostUsd   float64   `json:"costUsd"`
}

func (s *Server) coreUsage(ctx context.Context, from, to string) ([]coreUsageRow, error) {
	if s.cfg.CoreURL == "" || s.cfg.Secret == "" {
		return nil, fmt.Errorf("core is not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(s.cfg.CoreURL, "/")+"/internal/v1/plugins/dashboards/usage/daily?from="+from+"&to="+to, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("core usage returned HTTP %d", resp.StatusCode)
	}
	var out struct {
		Items []coreUsageRow `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

type statAgg struct {
	user       uuid.UUID
	runs       int
	ok         int
	failed     int
	generation int
	tokensIn   int
	tokensOut  int
	cost       float64
	costChat   float64
	last       *time.Time
}

// helper to keep the unused imports honest while the chat usage integration is
// wired through the core in a follow-up contract.
var (
	_ = context.Background
	_ = fmt.Sprintf
	_ = io.EOF
)
