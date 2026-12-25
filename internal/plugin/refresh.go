package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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

func (s *Server) modelChat(ctx context.Context, choice *ModelChoice, userID uuid.UUID, system, user string, jsonMode bool) (*chatReply, error) {
	if choice == nil || strings.TrimSpace(choice.ConnectionID) == "" || strings.TrimSpace(choice.Model) == "" {
		return nil, fmt.Errorf("model is not configured")
	}
	if s.cfg.CoreURL == "" || s.cfg.Secret == "" {
		return nil, fmt.Errorf("NABU_CORE_URL or PLUGIN_SECRET is not configured")
	}
	payload := map[string]any{
		"connectionId": choice.ConnectionID,
		"model":        choice.Model,
		"system":       system,
		"user":         user,
		"json":         jsonMode,
	}
	if userID != uuid.Nil {
		payload["userId"] = userID.String()
	}
	body, _ := json.Marshal(payload)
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
		"The data MUST be in DatavizData format: an object with labels (array of strings) and series (array of objects with name and numeric values), " +
		"or an object with value for kpi. For candlestick use series[].candles with open/high/low/close. " +
		"For waterfall, series[0].values is the starting absolute value followed by signed deltas; put the final absolute total in the top-level total field (and optional totalLabel), never as another value in the series. " +
		"Never return row objects such as {data:[{name, value}]}; convert rows to labels and series. " +
		"Respect these limits: at most 8 series, at most 2000 points per series, at most 512 KiB JSON. " +
		"If data does not fit, aggregate or filter it. An empty valid result is allowed when the contract permits it."
}

func dataShapeHint(chartType string) string {
	if chartType == "kpi" {
		return `Required data shape: {"value": 123, "delta": "+5%"}`
	}
	if chartType == "candlestick" {
		return `Required data shape: {"labels":["2026-01-01"],"series":[{"name":"Price","candles":[{"open":1,"high":2,"low":0.5,"close":1.5}]}]}`
	}
	if chartType == "scatter" {
		return `Required data shape: {"labels":[],"series":[{"name":"Points","values":[[1,2],[3,4]]}]}`
	}
	if chartType == "pie" {
		return `Required data shape: {"labels":["A","B"],"series":[{"name":"Share","values":[60,40]}]}`
	}
	if chartType == "waterfall" {
		return `Required data shape: {"labels":["Base","Volume","Costs"],"series":[{"name":"Factors","values":[100,24,-18]}],"total":106,"totalLabel":"Total"} — values are the starting bar followed by signed deltas; total is the final absolute value, not a delta in the series`
	}
	return `Required data shape: {"labels":["A","B"],"series":[{"name":"Series 1","values":[10,20]}]}`
}

func dataUserPrompt(v *Visualization, previousError string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Visualization: %s (%s).\n", v.Title, v.ChartType)
	fmt.Fprintf(&b, "Data prompt: %s\n", v.DataPrompt)
	fmt.Fprintf(&b, "%s\n", dataShapeHint(v.ChartType))
	fmt.Fprintf(&b, "JSON Schema contract:\n%s\n", string(v.DataContract))
	if previousError != "" {
		fmt.Fprintf(&b, "Previous attempt was rejected by validation: %s\nFix the answer and return valid JSON only.\n", previousError)
	}
	return b.String()
}

func (s *Server) recordRun(ctx context.Context, dashboardID, vizID *uuid.UUID, owner uuid.UUID, kind string, attempt int, status, errClass, errText string, reply *chatReply, model *string) {
	s.recordRunForJob(ctx, uuid.Nil, dashboardID, vizID, owner, kind, attempt, status, errClass, errText, reply, model)
}

func (s *Server) recordRunForJob(ctx context.Context, jobID uuid.UUID, dashboardID, vizID *uuid.UUID, owner uuid.UUID, kind string, attempt int, status, errClass, errText string, reply *chatReply, model *string) {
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
	var jobRef *uuid.UUID
	if jobID != uuid.Nil {
		jobRef = &jobID
	}
	_, _ = s.pool.Exec(ctx, `INSERT INTO dashboard_refresh_runs
		(dashboard_id, visualization_id, owner_id, job_run_id, kind, attempt, status, error_class, error_text, model, connection_id, tokens_in, tokens_out, cost_usd, finished_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,now())`,
		dashboardID, vizID, owner, jobRef, kind, attempt, status, errClassPtr, errTextPtr, model, connID, promptTokens, completionTokens, cost)
}

func (s *Server) generateVisualization(ctx context.Context, owner, vizID uuid.UUID, kind string) error {
	v, _, ok, err := s.getVisualization(ctx, owner, vizID)
	if err != nil || !ok {
		return fmt.Errorf("visualization not found")
	}
	if _, err := s.pool.Exec(ctx, `UPDATE visualizations SET data_status='generating', last_error=NULL, updated_at=now() WHERE id=$1`, vizID); err != nil {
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
				reply, err = s.modelChat(ctx, model, owner, system, user, true)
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
			if err := validateData(v.DataContract, data, v.ChartType); err != nil {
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
	if refreshed, _, ok, _ := s.getVisualization(ctx, owner, vizID); ok && refreshed != nil {
		s.refreshCards(ctx, owner, refreshed)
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
	if d == nil {
		return nil
	}
	return s.ensureDispatcherJob(ctx)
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

// coreChatRequest calls the internal chat bridge of nabu-core. The plugin
// keeps only the binding of a dashboard to a hidden task conversation; the
// messages, attachments, voice marks and answers live in nabu-core.
func (s *Server) coreChatRequest(ctx context.Context, method, path string, body any) (int, []byte, error) {
	if s.cfg.CoreURL == "" || s.cfg.Secret == "" {
		return 0, nil, fmt.Errorf("NABU_CORE_URL or PLUGIN_SECRET is not configured")
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(s.cfg.CoreURL, "/")+"/internal/v1/plugins/dashboards"+path, rd)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode >= 400 {
		var ae struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &ae)
		if ae.Error.Message != "" {
			return resp.StatusCode, data, &httpErr{status: resp.StatusCode, code: ae.Error.Code, msg: ae.Error.Message}
		}
		return resp.StatusCode, data, fmt.Errorf("core chat %s %s returned HTTP %d", method, path, resp.StatusCode)
	}
	return resp.StatusCode, data, nil
}

func (s *Server) coreCreateConversation(ctx context.Context, uid uuid.UUID, title string) (uuid.UUID, error) {
	status, data, err := s.coreChatRequest(ctx, http.MethodPost, "/chat/users/"+uid.String()+"/conversations", map[string]any{"title": title})
	if err != nil {
		return uuid.Nil, err
	}
	if status >= 400 {
		return uuid.Nil, fmt.Errorf("core chat create returned HTTP %d", status)
	}
	var out struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.ID == uuid.Nil {
		return uuid.Nil, fmt.Errorf("core chat create: bad answer")
	}
	return out.ID, nil
}

// dashboardConversation returns the hidden task conversation bound to the
// user and dashboard, creating it on the first open.
func (s *Server) dashboardConversation(ctx context.Context, uid, dashboardID uuid.UUID, title string) (uuid.UUID, error) {
	var convID uuid.UUID
	err := s.pool.QueryRow(ctx, `SELECT conversation_id FROM dashboard_chats WHERE user_id=$1 AND dashboard_id=$2`, uid, dashboardID).Scan(&convID)
	if err == nil && convID != uuid.Nil {
		return convID, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, err
	}
	convID, err = s.coreCreateConversation(ctx, uid, "Дашборд: "+title)
	if err != nil {
		return uuid.Nil, err
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO dashboard_chats (user_id, dashboard_id, conversation_id) VALUES ($1,$2,$3)
		ON CONFLICT (user_id, dashboard_id) DO UPDATE SET conversation_id=EXCLUDED.conversation_id`, uid, dashboardID, convID)
	if err != nil {
		return uuid.Nil, err
	}
	return convID, nil
}

func dashboardChatContext(dashboardID uuid.UUID, title string) json.RawMessage {
	msgCtx, _ := json.Marshal(map[string]any{
		"plugin": "dashboards", "dashboardId": dashboardID, "title": title,
		"instructions": "This is the chat of dashboard \"" + title + "\" (" + dashboardID.String() + "). " +
			"Use the dashboard_* tools to read or change it. To add a chart, call dashboard_visualization_create with dashboardId set to this dashboard; data generation runs in the background. " +
			"Check the dashboard with dashboard_get before saying it is read-only.",
	})
	return msgCtx
}

func (s *Server) dashboardChatMessages(ctx context.Context, uid, dashboardID uuid.UUID, query string) (int, []byte, error) {
	d, _, _, err := s.getDashboard(ctx, uid, dashboardID)
	if err != nil || d == nil {
		return 0, nil, badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
	}
	convID, err := s.dashboardConversation(ctx, uid, dashboardID, d.Title)
	if err != nil {
		return 0, nil, err
	}
	if query == "" {
		query = "limit=100"
	}
	return s.coreChatRequest(ctx, http.MethodGet, "/chat/users/"+uid.String()+"/conversations/"+convID.String()+"/messages?"+query, nil)
}

func (s *Server) sendDashboardChatMessage(ctx context.Context, uid, dashboardID uuid.UUID, text string, attachmentIDs []string, voice bool) (int, []byte, error) {
	d, _, _, err := s.getDashboard(ctx, uid, dashboardID)
	if err != nil || d == nil {
		return 0, nil, badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
	}
	convID, err := s.dashboardConversation(ctx, uid, dashboardID, d.Title)
	if err != nil {
		return 0, nil, err
	}
	body := map[string]any{
		"text": text, "context": dashboardChatContext(dashboardID, d.Title),
		"attachmentIds": attachmentIDs, "voice": voice,
	}
	return s.coreChatRequest(ctx, http.MethodPost, "/chat/users/"+uid.String()+"/conversations/"+convID.String()+"/messages", body)
}

// coreGenerateAgent runs one generation through the owner's personal agent with
// the dashboard model override and plugin usage attribution.
func (s *Server) coreGenerateAgent(ctx context.Context, uid uuid.UUID, model *ModelChoice, system, prompt, purpose string) (string, error) {
	convID, err := s.coreCreateConversation(ctx, uid, "Dashboard data generation")
	if err != nil {
		return "", err
	}
	status, data, err := s.coreChatRequest(ctx, http.MethodPost, "/chat/users/"+uid.String()+"/conversations/"+convID.String()+"/messages", map[string]any{
		"text":    "[Data generation task. " + system + "]\n" + prompt,
		"context": map[string]any{"plugin": "dashboards", "purpose": purpose},
		"model":   model,
		"purpose": purpose,
	})
	if err != nil {
		return "", err
	}
	if status >= 400 {
		return "", fmt.Errorf("core chat message returned HTTP %d", status)
	}
	var posted struct {
		MessageID uuid.UUID `json:"messageId"`
	}
	if err := json.Unmarshal(data, &posted); err != nil || posted.MessageID == uuid.Nil {
		return "", fmt.Errorf("core chat message: bad answer")
	}
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		status, data, err := s.coreChatRequest(ctx, http.MethodGet, "/chat/users/"+uid.String()+"/messages/"+posted.MessageID.String()+"/answer", nil)
		if err != nil {
			return "", err
		}
		var answer struct {
			Status    string `json:"status"`
			Text      string `json:"text"`
			ErrorText string `json:"errorText"`
		}
		if err := json.Unmarshal(data, &answer); err != nil {
			return "", fmt.Errorf("core chat answer: bad answer")
		}
		if status >= 400 {
			return "", fmt.Errorf("core chat answer returned HTTP %d", status)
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
