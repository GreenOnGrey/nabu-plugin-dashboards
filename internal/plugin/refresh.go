package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// FTR.NAB.DSH-0002: data generation through the core model gateway, contract
// validation with three attempts and scheduled/manual refreshes.

type chatReply struct {
	Text         string  `json:"text"`
	Model        string  `json:"model"`
	ConnectionID string  `json:"connectionId"`
	CostUSD      float64 `json:"costUsd"`
	Usage        struct {
		PromptTokens     int `json:"promptTokens"`
		CompletionTokens int `json:"completionTokens"`
	} `json:"usage"`
}

func (s *Server) modelChat(ctx context.Context, choice *ModelChoice, system, user string, jsonMode bool) (*chatReply, error) {
	if choice == nil || strings.TrimSpace(choice.ConnectionID) == "" || strings.TrimSpace(choice.Model) == "" {
		return nil, fmt.Errorf("model is not configured")
	}
	if s.cfg.CoreURL == "" || s.cfg.Secret == "" {
		return nil, fmt.Errorf("NABU_CORE_URL or PLUGIN_SECRET is not configured")
	}
	body, _ := json.Marshal(map[string]any{
		"connectionId": choice.ConnectionID,
		"model":        choice.Model,
		"system":       system,
		"user":         user,
		"json":         jsonMode,
	})
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(s.cfg.CoreURL, "/")+"/internal/v1/plugins/dashboards/models/chat", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("core model gateway: %w", err)
	}
	defer resp.Body.Close()
	raw := make([]byte, 0, 4096)
	buf := make([]byte, 32*1024)
	for {
		n, e := resp.Body.Read(buf)
		if n > 0 {
			raw = append(raw, buf[:n]...)
			if len(raw) > 8<<20 {
				return nil, fmt.Errorf("core model gateway answer is too large")
			}
		}
		if e != nil {
			break
		}
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("core model gateway returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out chatReply
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("core model gateway answer is not JSON")
	}
	return &out, nil
}

func (s *Server) resolveModel(ctx context.Context, viz *Visualization) (*ModelChoice, error) {
	if viz.DashboardID != nil {
		var conn, model *string
		err := s.pool.QueryRow(ctx, `SELECT model_connection_id::text, model FROM dashboards WHERE id=$1`, *viz.DashboardID).Scan(&conn, &model)
		if err == nil && conn != nil && model != nil && *conn != "" && *model != "" {
			return &ModelChoice{ConnectionID: *conn, Model: *model}, nil
		}
	}
	st, err := s.settings(ctx)
	if err != nil {
		return nil, err
	}
	if st.DefaultModel != nil {
		return st.DefaultModel, nil
	}
	return nil, fmt.Errorf("no model configured: set a dashboard model or the plugin default model")
}

func dataSystemPrompt() string {
	return "You are the data agent of a Nabu dashboard visualization. " +
		"Use the user's available data sources and tools to obtain the requested data. " +
		"Return ONLY a JSON value that satisfies the provided JSON Schema contract; no prose, no markdown fences. " +
		"Respect these limits: at most 8 series, at most 2000 points per series, at most 512 KiB JSON. " +
		"If data does not fit, aggregate or filter it. An empty valid result is allowed when the contract permits it."
}

func dataUserPrompt(v *Visualization, previousError string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Visualization: %s (%s).\n", v.Title, v.ChartType)
	fmt.Fprintf(&b, "Data prompt: %s\n", v.DataPrompt)
	fmt.Fprintf(&b, "JSON Schema contract:\n%s\n", string(v.DataContract))
	if previousError != "" {
		fmt.Fprintf(&b, "Previous attempt was rejected by validation: %s\nFix the answer and return valid JSON only.\n", previousError)
	}
	return b.String()
}

func (s *Server) recordRun(ctx context.Context, dashboardID, vizID *uuid.UUID, owner uuid.UUID, kind string, attempt int, status, errClass, errText string, reply *chatReply, model *string) {
	var connID *uuid.UUID
	var promptTokens, completionTokens int
	var cost float64
	if reply != nil {
		if c, err := uuid.Parse(reply.ConnectionID); err == nil {
			connID = &c
		}
		promptTokens = reply.Usage.PromptTokens
		completionTokens = reply.Usage.CompletionTokens
		cost = reply.CostUSD
	}
	var errTextPtr *string
	if errText != "" {
		errTextPtr = &errText
	}
	var errClassPtr *string
	if errClass != "" {
		errClassPtr = &errClass
	}
	_, _ = s.pool.Exec(ctx, `INSERT INTO dashboard_refresh_runs
		(dashboard_id, visualization_id, owner_id, kind, attempt, status, error_class, error_text, model, connection_id, tokens_in, tokens_out, cost_usd, finished_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,now())`,
		dashboardID, vizID, owner, kind, attempt, status, errClassPtr, errTextPtr, model, connID, promptTokens, completionTokens, cost)
}

func (s *Server) generateVisualization(ctx context.Context, owner, vizID uuid.UUID, kind string) error {
	v, _, ok, err := s.getVisualization(ctx, owner, vizID)
	if err != nil || !ok {
		return fmt.Errorf("visualization not found")
	}
	if _, err := s.pool.Exec(ctx, `UPDATE visualizations SET data_status='generating', updated_at=now() WHERE id=$1`, vizID); err != nil {
		return err
	}
	model, merr := s.resolveModel(ctx, v)
	if merr != nil && s.cfg.CoreURL != "" && s.cfg.Secret != "" {
		model, merr = nil, nil
	}
	var lastErr string
	if merr != nil && (s.cfg.CoreURL == "" || s.cfg.Secret == "") {
		lastErr = merr.Error()
	} else {
		useAgent := s.cfg.CoreURL != "" && s.cfg.Secret != ""
		for attempt := 1; attempt <= 3; attempt++ {
			system := dataSystemPrompt()
			user := dataUserPrompt(v, lastErr)
			var text string
			var reply *chatReply
			var err error
			if useAgent {
				text, err = s.coreGenerateAgent(ctx, owner, model, system, user, "generation")
			} else {
				reply, err = s.modelChat(ctx, model, system, user, true)
				if reply != nil {
					text = reply.Text
				}
			}
			if err != nil {
				lastErr = err.Error()
				var mn *string
				if model != nil {
					mn = &model.Model
				}
				s.recordRun(ctx, v.DashboardID, &vizID, owner, kind, attempt, "failed", "agent_error", lastErr, reply, mn)
				continue
			}
			data := extractJSON(text)
			if err := validateData(v.DataContract, data); err != nil {
				lastErr = err.Error()
				var mn *string
				if model != nil {
					mn = &model.Model
				}
				s.recordRun(ctx, v.DashboardID, &vizID, owner, kind, attempt, "failed", "validation_failed", lastErr, reply, mn)
				continue
			}
			_, err = s.pool.Exec(ctx, `UPDATE visualizations SET data=$2, data_status='ready', last_error=NULL,
				last_refreshed_at=now(), updated_at=now() WHERE id=$1`, vizID, data)
			if err != nil {
				return err
			}
			var mn *string
			if model != nil {
				mn = &model.Model
			}
			s.recordRun(ctx, v.DashboardID, &vizID, owner, kind, attempt, "ok", "", "", reply, mn)
			if refreshed, _, ok, _ := s.getVisualization(ctx, owner, vizID); ok && refreshed != nil {
				s.refreshCards(ctx, owner, refreshed)
			}
			return nil
		}
	}
	// All attempts failed: keep the previous successful data as stale when it
	// exists, otherwise mark the visualization as error.
	var oldData []byte
	_ = s.pool.QueryRow(ctx, `SELECT data FROM visualizations WHERE id=$1`, vizID).Scan(&oldData)
	status := "error"
	if len(bytes.TrimSpace(oldData)) > 0 && string(oldData) != "null" {
		status = "stale"
	}
	_, _ = s.pool.Exec(ctx, `UPDATE visualizations SET data_status=$2, last_error=$3, updated_at=now() WHERE id=$1`, vizID, status, lastErr)
	if merr != nil {
		s.recordRun(ctx, v.DashboardID, &vizID, owner, kind, 1, "failed", "model_error", lastErr, nil, nil)
	}
	return fmt.Errorf("%s", lastErr)
}

func (s *Server) refreshDashboard(ctx context.Context, owner, dashboardID, jobRunID uuid.UUID, kind string) error {
	// One active refresh per dashboard.
	var active *uuid.UUID
	_ = s.pool.QueryRow(ctx, `SELECT refresh_run_id FROM dashboards WHERE id=$1`, dashboardID).Scan(&active)
	if active != nil && *active != uuid.Nil && kind == "dashboard_refresh" {
		return nil
	}
	runID := uuid.New()
	_, _ = s.pool.Exec(ctx, `UPDATE dashboards SET refresh_run_id=$2 WHERE id=$1`, dashboardID, runID)
	defer func() {
		_, _ = s.pool.Exec(context.Background(), `UPDATE dashboards SET refresh_run_id=NULL WHERE id=$1 AND refresh_run_id=$2`, dashboardID, runID)
	}()
	var firstErr error
	rows, err := s.pool.Query(ctx, `SELECT id FROM visualizations WHERE dashboard_id=$1 ORDER BY layout_y, layout_x, created_at`, dashboardID)
	if err != nil {
		return err
	}
	ids := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		if err := s.generateVisualization(ctx, owner, id, kind); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return firstErr
	}
	return nil
}

func (s *Server) startDashboardRefresh(ctx context.Context, owner, dashboardID uuid.UUID, kind string, jobRunID uuid.UUID) (uuid.UUID, error) {
	var active *uuid.UUID
	if err := s.pool.QueryRow(ctx, `SELECT refresh_run_id FROM dashboards WHERE id=$1`, dashboardID).Scan(&active); err != nil {
		return uuid.Nil, err
	}
	if active != nil && *active != uuid.Nil {
		return uuid.Nil, badCode(http.StatusConflict, "refresh_in_progress", "refresh is already running")
	}
	runID := uuid.New()
	if _, err := s.pool.Exec(ctx, `UPDATE dashboards SET refresh_run_id=$2 WHERE id=$1`, dashboardID, runID); err != nil {
		return uuid.Nil, err
	}
	go func() {
		defer func() {
			_, _ = s.pool.Exec(context.Background(), `UPDATE dashboards SET refresh_run_id=NULL WHERE id=$1 AND refresh_run_id=$2`, dashboardID, runID)
		}()
		_ = s.refreshDashboardLocked(context.Background(), owner, dashboardID, jobRunID, kind)
	}()
	return runID, nil
}

// refreshDashboardLocked is refreshDashboard for callers that already took the
// dashboard refresh mark.
func (s *Server) refreshDashboardLocked(ctx context.Context, owner, dashboardID, jobRunID uuid.UUID, kind string) error {
	rows, err := s.pool.Query(ctx, `SELECT id FROM visualizations WHERE dashboard_id=$1 ORDER BY layout_y, layout_x, created_at`, dashboardID)
	if err != nil {
		return err
	}
	ids := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	var firstErr error
	for _, id := range ids {
		if err := s.generateVisualization(ctx, owner, id, kind); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ─── core jobs ──────────────────────────────────────────────────────

func cronFor(d Dashboard, timezone string) string {
	if d.RefreshInterval == "1h" {
		return "0 * * * *"
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(d.ID.String()))
	minute := int(h.Sum32() % 60)
	if d.RefreshInterval == "1w" {
		return fmt.Sprintf("%d 3 * * 1", minute)
	}
	return fmt.Sprintf("%d 3 * * *", minute)
}

func (s *Server) ownerTimezone(ctx context.Context, uid uuid.UUID) string {
	if s.cfg.CoreURL == "" || s.cfg.Secret == "" {
		return "UTC"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(s.cfg.CoreURL, "/")+"/internal/v1/plugins/dashboards/users/"+uid.String()+"/profile", nil)
	if err != nil {
		return "UTC"
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return "UTC"
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "UTC"
	}
	var out struct {
		Timezone string `json:"timezone"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) != nil || out.Timezone == "" {
		return "UTC"
	}
	return out.Timezone
}

func (s *Server) syncCoreJob(ctx context.Context, d *Dashboard) error {
	if s.cfg.CoreURL == "" || s.cfg.Secret == "" || d == nil {
		return nil
	}
	tz := s.ownerTimezone(ctx, d.OwnerID)
	body, _ := json.Marshal(map[string]any{
		"kind":     "dashboards.refresh",
		"schedule": cronFor(*d, tz),
		"timezone": tz,
		"payload":  map[string]any{"dashboardId": d.ID},
		"userId":   d.OwnerID,
	})
	method := http.MethodPost
	target := strings.TrimRight(s.cfg.CoreURL, "/") + "/internal/v1/plugins/dashboards/jobs"
	if d != nil {
		var existing *uuid.UUID
		_ = s.pool.QueryRow(ctx, `SELECT core_job_id FROM dashboards WHERE id=$1`, d.ID).Scan(&existing)
		if existing != nil {
			method = http.MethodPatch
			target += "/" + existing.String()
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("core job API returned HTTP %d", resp.StatusCode)
	}
	if method == http.MethodPost {
		var out struct {
			ID uuid.UUID `json:"id"`
		}
		if json.NewDecoder(resp.Body).Decode(&out) == nil && out.ID != uuid.Nil {
			_, _ = s.pool.Exec(ctx, `UPDATE dashboards SET core_job_id=$2 WHERE id=$1`, d.ID, out.ID)
		}
	}
	return nil
}

func (s *Server) coreDeleteJob(ctx context.Context, jobID uuid.UUID) {
	if s.cfg.CoreURL == "" || s.cfg.Secret == "" {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		strings.TrimRight(s.cfg.CoreURL, "/")+"/internal/v1/plugins/dashboards/jobs/"+jobID.String(), nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
}

func (s *Server) answerDashboardChat(ctx context.Context, uid, dashboardID uuid.UUID, text string) (string, error) {
	d, vizs, _, err := s.getDashboard(ctx, uid, dashboardID)
	if err != nil || d == nil {
		return "", badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
	}
	if s.cfg.CoreURL != "" && s.cfg.Secret != "" {
		if answer, err := s.coreAgentChat(ctx, uid, dashboardID, d.Title, text); err == nil {
			return answer, nil
		}
	}
	st, _ := s.settings(ctx)
	model := st.DefaultModel
	if d.Model != nil {
		model = d.Model
	}
	if model == nil {
		return "The model is not configured. Ask an administrator to set the default model in the dashboards plugin settings.", nil
	}
	var summary strings.Builder
	fmt.Fprintf(&summary, "Dashboard: %s\n", d.Title)
	for _, v := range vizs {
		fmt.Fprintf(&summary, "- %s (%s), status=%s\n", v.Title, v.ChartType, v.DataStatus)
		if len(v.Data) > 0 {
			data := string(v.Data)
			if len(data) > 4000 {
				data = data[:4000] + "…"
			}
			fmt.Fprintf(&summary, "  data: %s\n", data)
		}
	}
	reply, err := s.modelChat(ctx, model, "You are Nabu, the personal assistant of the user. Answer about the current dashboard and its data. Be concise. You cannot modify the dashboard from this chat.", summary.String()+"\nUser: "+text, false)
	if err != nil {
		return "", err
	}
	s.recordRun(ctx, &dashboardID, nil, uid, "chat", 1, "ok", "", "", reply, &model.Model)
	return reply.Text, nil
}

// coreAgentChat uses the core personal-agent chat bridge: a dedicated hidden
// topic per user+dashboard keeps the context and history of the conversation.
func (s *Server) coreAgentChat(ctx context.Context, uid, dashboardID uuid.UUID, title, text string) (string, error) {
	base := strings.TrimRight(s.cfg.CoreURL, "/") + "/internal/v1/plugins/dashboards"
	convID := ""
	_ = s.pool.QueryRow(ctx, `SELECT conversation_id::text FROM dashboard_chats WHERE user_id=$1 AND dashboard_id=$2`, uid, dashboardID).Scan(&convID)
	if convID == "" {
		body, _ := json.Marshal(map[string]any{"title": "Дашборд: " + title})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/chat/users/"+uid.String()+"/conversations", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			return "", fmt.Errorf("core chat create returned HTTP %d", resp.StatusCode)
		}
		var out struct {
			ID uuid.UUID `json:"id"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.ID == uuid.Nil {
			return "", fmt.Errorf("core chat create: bad answer")
		}
		convID = out.ID.String()
		_, _ = s.pool.Exec(ctx, `INSERT INTO dashboard_chats (user_id, dashboard_id, conversation_id) VALUES ($1,$2,$3)
			ON CONFLICT (user_id, dashboard_id) DO UPDATE SET conversation_id=EXCLUDED.conversation_id`, uid, dashboardID, out.ID)
	}
	msgCtx, _ := json.Marshal(map[string]any{"plugin": "dashboards", "dashboardId": dashboardID, "title": title})
	body, _ := json.Marshal(map[string]any{"text": text, "context": json.RawMessage(msgCtx)})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/chat/users/"+uid.String()+"/conversations/"+convID+"/messages", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("core chat message returned HTTP %d", resp.StatusCode)
	}
	var posted struct {
		MessageID uuid.UUID `json:"messageId"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&posted); err != nil || posted.MessageID == uuid.Nil {
		return "", fmt.Errorf("core chat message: bad answer")
	}
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet,
			base+"/chat/users/"+uid.String()+"/messages/"+posted.MessageID.String()+"/answer", nil)
		req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			return "", err
		}
		var answer struct {
			Status    string `json:"status"`
			Text      string `json:"text"`
			ErrorText string `json:"errorText"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&answer)
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			return "", fmt.Errorf("core chat answer returned HTTP %d", resp.StatusCode)
		}
		switch answer.Status {
		case "done":
			return answer.Text, nil
		case "failed", "cancelled":
			if answer.ErrorText != "" {
				return "", fmt.Errorf("%s", answer.ErrorText)
			}
			return "", fmt.Errorf("personal agent failed")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return "", fmt.Errorf("personal agent did not answer in time")
}

// coreGenerateAgent runs one generation through the owner's personal agent with
// the dashboard model override and plugin usage attribution.
func (s *Server) coreGenerateAgent(ctx context.Context, uid uuid.UUID, model *ModelChoice, system, prompt, purpose string) (string, error) {
	base := strings.TrimRight(s.cfg.CoreURL, "/") + "/internal/v1/plugins/dashboards"
	createBody, _ := json.Marshal(map[string]any{"title": "Dashboard data generation"})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/chat/users/"+uid.String()+"/conversations", bytes.NewReader(createBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	var created struct {
		ID uuid.UUID `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()
	if resp.StatusCode >= 400 || created.ID == uuid.Nil {
		return "", fmt.Errorf("core chat create returned HTTP %d", resp.StatusCode)
	}
	msgBody, _ := json.Marshal(map[string]any{
		"text":    "[Data generation task. " + system + "]\n" + prompt,
		"context": map[string]any{"plugin": "dashboards", "purpose": purpose},
		"model":   model,
		"purpose": purpose,
	})
	req, _ = http.NewRequestWithContext(ctx, http.MethodPost, base+"/chat/users/"+uid.String()+"/conversations/"+created.ID.String()+"/messages", bytes.NewReader(msgBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	resp, err = (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	var posted struct {
		MessageID uuid.UUID `json:"messageId"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&posted)
	resp.Body.Close()
	if resp.StatusCode >= 400 || posted.MessageID == uuid.Nil {
		return "", fmt.Errorf("core chat message returned HTTP %d", resp.StatusCode)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet,
			base+"/chat/users/"+uid.String()+"/messages/"+posted.MessageID.String()+"/answer", nil)
		req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			return "", err
		}
		var answer struct {
			Status    string `json:"status"`
			Text      string `json:"text"`
			ErrorText string `json:"errorText"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&answer)
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			return "", fmt.Errorf("core chat answer returned HTTP %d", resp.StatusCode)
		}
		switch answer.Status {
		case "done":
			return answer.Text, nil
		case "failed", "cancelled":
			if answer.ErrorText != "" {
				return "", fmt.Errorf("%s", answer.ErrorText)
			}
			return "", fmt.Errorf("personal agent failed")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return "", fmt.Errorf("personal agent did not answer in time")
}
