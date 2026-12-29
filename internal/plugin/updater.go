package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// FTR.NAB.DSH-0002: unified update queue executed by the dashboards-updater
// service agent in nabu-core.

type refreshJob struct {
	ID              uuid.UUID
	OwnerID         uuid.UUID
	DashboardID     *uuid.UUID
	VisualizationID *uuid.UUID
	Kind            string
}

func stableMinute(id uuid.UUID) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id.String()))
	return int(h.Sum32() % 60)
}

func nextDue(interval string, id uuid.UUID, tz string) time.Time {
	loc := time.UTC
	if l, err := time.LoadLocation(tz); err == nil {
		loc = l
	}
	now := time.Now().In(loc)
	switch interval {
	case "1h":
		return now.Truncate(time.Hour).Add(time.Hour)
	case "1w":
		h := stableMinute(id)
		next := time.Date(now.Year(), now.Month(), now.Day(), 3, h, 0, 0, loc)
		for next.Weekday() != time.Monday || !next.After(now) {
			next = next.AddDate(0, 0, 1)
		}
		return next
	default:
		h := stableMinute(id)
		next := time.Date(now.Year(), now.Month(), now.Day(), 3, h, 0, 0, loc)
		if !next.After(now) {
			next = next.AddDate(0, 0, 1)
		}
		return next
	}
}

func (s *Server) rescheduleDashboard(ctx context.Context, d Dashboard) error {
	tz := s.ownerTimezone(ctx, d.OwnerID)
	next := nextDue(d.RefreshInterval, d.ID, tz)
	_, err := s.pool.Exec(ctx, `UPDATE dashboards SET next_refresh_at=$2, owner_timezone=$3 WHERE id=$1`, d.ID, next, tz)
	return err
}

type coreJob struct {
	ID       uuid.UUID  `json:"id"`
	Kind     string     `json:"kind"`
	UserID   *uuid.UUID `json:"userId,omitempty"`
	Schedule *string    `json:"schedule,omitempty"`
	State    string     `json:"state"`
}

func (s *Server) listCoreJobs(ctx context.Context, kind, state string) ([]coreJob, error) {
	if s.cfg.CoreURL == "" || s.cfg.Secret == "" {
		return nil, nil
	}
	url := strings.TrimRight(s.cfg.CoreURL, "/") + "/internal/v1/plugins/dashboards/jobs"
	sep := "?"
	if kind != "" {
		url += sep + "kind=" + kind
		sep = "&"
	}
	if state != "" {
		url += sep + "state=" + state
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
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
		return nil, fmt.Errorf("core job list returned HTTP %d", resp.StatusCode)
	}
	var out struct {
		Items []coreJob `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

func (s *Server) createDispatcherJob(ctx context.Context) (uuid.UUID, error) {
	body, _ := json.Marshal(map[string]any{"kind": "dashboards.refresh", "schedule": "* * * * *", "payload": map[string]any{}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(s.cfg.CoreURL, "/")+"/internal/v1/plugins/dashboards/jobs", bytes.NewReader(body))
	if err != nil {
		return uuid.Nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return uuid.Nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return uuid.Nil, fmt.Errorf("core job create returned HTTP %d", resp.StatusCode)
	}
	var out struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.ID == uuid.Nil {
		return uuid.Nil, fmt.Errorf("core job create: bad answer")
	}
	return out.ID, nil
}

func (s *Server) storeDispatcherJobID(ctx context.Context, id uuid.UUID) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO plugin_settings (key, value, updated_at)
		VALUES ('dashboards', jsonb_build_object('dispatcherJobId', $1::text), now())
		ON CONFLICT (key) DO UPDATE SET
			value = plugin_settings.value || jsonb_build_object('dispatcherJobId', $1::text),
			updated_at = now()`, id.String())
	return err
}

func (s *Server) patchCoreJob(ctx context.Context, id uuid.UUID, body map[string]any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch,
		strings.TrimRight(s.cfg.CoreURL, "/")+"/internal/v1/plugins/dashboards/jobs/"+id.String(), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("core job patch returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// ensureDispatcherJob keeps one system job in core that wakes the plugin dispatcher.
// A stored id is checked against the core list: a missing, errored, paused or
// cancelled job is recreated or reactivated and its id stored again.
func (s *Server) ensureDispatcherJob(ctx context.Context) error {
	if s.cfg.CoreURL == "" || s.cfg.Secret == "" {
		return nil
	}
	s.dispatcherMu.Lock()
	defer s.dispatcherMu.Unlock()
	st, err := s.settings(ctx)
	if err != nil {
		return err
	}
	jobs, err := s.listCoreJobs(ctx, "dashboards.refresh", "")
	if err != nil {
		return err
	}
	var stored *coreJob
	var candidates []coreJob
	for i := range jobs {
		j := &jobs[i]
		if j.Kind != "dashboards.refresh" || (j.UserID != nil && *j.UserID != uuid.Nil) {
			continue
		}
		if j.State == "cancelled" || j.State == "done" {
			continue
		}
		if st.DispatcherJobID != "" && j.ID.String() == st.DispatcherJobID {
			stored = j
		}
		candidates = append(candidates, *j)
	}
	chosen := stored
	if chosen == nil {
		for i := range candidates {
			if candidates[i].State == "active" {
				chosen = &candidates[i]
				break
			}
		}
	}
	if chosen == nil && len(candidates) > 0 {
		chosen = &candidates[0]
	}
	var id uuid.UUID
	if chosen == nil {
		id, err = s.createDispatcherJob(ctx)
		if err != nil {
			return err
		}
	} else {
		id = chosen.ID
		const schedule = "* * * * *"
		switch {
		case chosen.State != "active":
			if err := s.patchCoreJob(ctx, id, map[string]any{"state": "active"}); err != nil {
				return err
			}
			if chosen.Schedule == nil || *chosen.Schedule != schedule {
				if err := s.patchCoreJob(ctx, id, map[string]any{"schedule": schedule}); err != nil {
					return err
				}
			}
		case chosen.Schedule == nil || *chosen.Schedule != schedule:
			if err := s.patchCoreJob(ctx, id, map[string]any{"schedule": schedule}); err != nil {
				return err
			}
		}
		for _, j := range candidates {
			if j.ID != id {
				s.coreDeleteJob(ctx, j.ID)
			}
		}
	}
	return s.storeDispatcherJobID(ctx, id)
}

func (s *Server) syncUpdaterAgent(ctx context.Context, st Settings) error {
	if s.cfg.CoreURL == "" || s.cfg.Secret == "" || st.DefaultModel == nil {
		return nil
	}
	thinking := ""
	if st.ThinkingOff {
		thinking = "off"
	}
	body, _ := json.Marshal(map[string]any{
		"connectionId": st.DefaultModel.ConnectionID, "model": st.DefaultModel.Model,
		"thinking": thinking, "timeoutSec": st.DashboardTimeoutMinutes * 60,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		strings.TrimRight(s.cfg.CoreURL, "/")+"/internal/v1/plugins/dashboards/service-agents/dashboards-updater/model", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("core service agent sync returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (s *Server) enqueueDashboard(owner, dashboardID uuid.UUID) error {
	if _, err := s.pool.Exec(context.Background(), `UPDATE visualizations SET data_status='generating', last_error=NULL, updated_at=now()
		WHERE dashboard_id=$1`, dashboardID); err != nil {
		return err
	}
	_, err := s.pool.Exec(context.Background(), `INSERT INTO dashboard_refresh_jobs (owner_id, dashboard_id, kind, due_at)
		VALUES ($1,$2,'dashboard',now())`, owner, dashboardID)
	return err
}

// failQueuedJobs closes queued jobs when the dispatcher cannot start them, so
// visualizations do not stay in the generating state forever.
func (s *Server) failQueuedJobs(errText string) {
	rows, err := s.pool.Query(context.Background(), `SELECT id, owner_id, dashboard_id, visualization_id FROM dashboard_refresh_jobs WHERE state='queued'`)
	if err != nil {
		return
	}
	type pending struct {
		id                 uuid.UUID
		ownerID            uuid.UUID
		dashboardID, vizID *uuid.UUID
	}
	var jobs []pending
	for rows.Next() {
		var p pending
		if rows.Scan(&p.id, &p.ownerID, &p.dashboardID, &p.vizID) == nil {
			jobs = append(jobs, p)
		}
	}
	rows.Close()
	for _, j := range jobs {
		_, _ = s.pool.Exec(context.Background(), `UPDATE dashboard_refresh_jobs SET state='error', error_text=$2, finished_at=now() WHERE id=$1`, j.id, errText)
		s.failJobVisualizations(refreshJob{ID: j.id, OwnerID: j.ownerID, DashboardID: j.dashboardID, VisualizationID: j.vizID}, errText)
	}
}

// failJobVisualizations closes every visualization still generating for a job
// that failed before the updater could report final data.
func (s *Server) failJobVisualizations(j refreshJob, errText string) {
	if errText == "" {
		return
	}
	ctx := context.Background()
	var ids []uuid.UUID
	if j.VisualizationID != nil {
		if _, err := s.pool.Exec(ctx, `UPDATE visualizations SET data_status=CASE WHEN data IS NULL OR data='null'::jsonb THEN 'error' ELSE 'stale' END,
			last_error=$2, updated_at=now() WHERE id=$1 AND data_status='generating'`, *j.VisualizationID, errText); err == nil {
			ids = append(ids, *j.VisualizationID)
		}
	} else if j.DashboardID != nil {
		if _, err := s.pool.Exec(ctx, `UPDATE visualizations SET data_status=CASE WHEN data IS NULL OR data='null'::jsonb THEN 'error' ELSE 'stale' END,
			last_error=$2, updated_at=now() WHERE dashboard_id=$1 AND data_status='generating'`, *j.DashboardID, errText); err == nil {
			if rows, err := s.pool.Query(ctx, `SELECT id FROM visualizations WHERE dashboard_id=$1`, *j.DashboardID); err == nil {
				for rows.Next() {
					var id uuid.UUID
					if rows.Scan(&id) == nil {
						ids = append(ids, id)
					}
				}
				rows.Close()
			}
		}
	}
	for _, id := range ids {
		if v, _, ok, err := s.getVisualization(ctx, j.OwnerID, id); err == nil && ok && v != nil {
			s.refreshCards(ctx, j.OwnerID, v)
		}
	}
}

func (s *Server) enqueueVisualization(owner, vizID uuid.UUID) error {
	var dashID *uuid.UUID
	if err := s.pool.QueryRow(context.Background(), `SELECT dashboard_id FROM visualizations WHERE id=$1`, vizID).Scan(&dashID); err != nil {
		return err
	}
	if _, err := s.pool.Exec(context.Background(), `UPDATE visualizations SET data_status='generating', last_error=NULL, updated_at=now() WHERE id=$1`, vizID); err != nil {
		return err
	}
	s.saveAttempts.Delete(vizID.String())
	_, err := s.pool.Exec(context.Background(), `INSERT INTO dashboard_refresh_jobs (owner_id, dashboard_id, visualization_id, kind, due_at)
		VALUES ($1,$2,$3,'visualization',now())`, owner, dashID, vizID)
	return err
}

// kickDispatch starts the queue in the background and closes jobs if the
// queue cannot be started, so visualizations do not stay generating forever.
func (s *Server) kickDispatch() {
	go func() {
		if err := s.dispatchDue(context.Background()); err != nil {
			s.failQueuedJobs(err.Error())
		}
	}()
}

// dispatchDue creates due jobs from schedules, claims up to N jobs and runs
// them through the dashboards-updater service agent concurrently. Only one
// pass runs at a time: a tick, a manual refresh and the core job share it.
func (s *Server) dispatchDue(ctx context.Context) error {
	if !s.dispatchMu.TryLock() {
		return nil
	}
	defer s.dispatchMu.Unlock()
	st, err := s.settings(ctx)
	if err != nil {
		return err
	}
	limit := st.ParallelDashboards
	if limit <= 0 {
		limit = 10
	}
	timeout := time.Duration(st.DashboardTimeoutMinutes) * time.Minute
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	// Schedules due dashboards -> queue rows.
	rows, err := s.pool.Query(ctx, `SELECT id, owner_id, refresh_interval FROM dashboards WHERE next_refresh_at IS NOT NULL AND next_refresh_at <= now()`)
	if err == nil {
		for rows.Next() {
			var id, owner uuid.UUID
			var iv string
			if rows.Scan(&id, &owner, &iv) == nil {
				archived := false
				_ = s.pool.QueryRow(ctx, `SELECT archived_at IS NOT NULL FROM dashboard_user_state WHERE user_id=$1`, owner).Scan(&archived)
				if archived {
					continue
				}
				var exists bool
				_ = s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM dashboard_refresh_jobs WHERE dashboard_id=$1 AND state IN ('queued','running'))`, id).Scan(&exists)
				if !exists {
					_, _ = s.pool.Exec(ctx, `INSERT INTO dashboard_refresh_jobs (owner_id, dashboard_id, kind, due_at) VALUES ($1,$2,'dashboard',now())`, owner, id)
				}
				_ = s.rescheduleDashboard(ctx, Dashboard{ID: id, OwnerID: owner, RefreshInterval: iv})
			}
		}
		rows.Close()
	}
	// Claim queued jobs while there is room for running jobs.
	var jobs []refreshJob
	err = func() error {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		var due int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM dashboard_refresh_jobs WHERE state='queued' AND due_at <= now()`).Scan(&due); err != nil {
			return err
		}
		if due == 0 {
			return nil
		}
		if st.DefaultModel == nil {
			return badCode(http.StatusUnprocessableEntity, "invalid_model", "default model is not configured")
		}
		var running int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM dashboard_refresh_jobs WHERE state='running'`).Scan(&running); err != nil {
			return err
		}
		free := limit - running
		if free <= 0 {
			return nil
		}
		cur, err := tx.Query(ctx, `SELECT id, owner_id, dashboard_id, visualization_id, kind FROM dashboard_refresh_jobs
			WHERE state='queued' AND due_at <= now() ORDER BY due_at LIMIT $1 FOR UPDATE SKIP LOCKED`, free)
		if err != nil {
			return err
		}
		for cur.Next() {
			var j refreshJob
			if err := cur.Scan(&j.ID, &j.OwnerID, &j.DashboardID, &j.VisualizationID, &j.Kind); err != nil {
				cur.Close()
				return err
			}
			jobs = append(jobs, j)
		}
		cur.Close()
		for _, j := range jobs {
			if _, err := tx.Exec(ctx, `UPDATE dashboard_refresh_jobs SET state='running', started_at=now() WHERE id=$1`, j.ID); err != nil {
				return err
			}
		}
		return tx.Commit(ctx)
	}()
	if err != nil || len(jobs) == 0 {
		return err
	}
	var wg sync.WaitGroup
	for _, j := range jobs {
		j := j
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.runRefreshJob(ctx, j, timeout)
		}()
	}
	wg.Wait()
	return nil
}

func (s *Server) runRefreshJob(ctx context.Context, j refreshJob, timeout time.Duration) {
	jobCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var errText string
	var coreRunID *uuid.UUID
	defer func() {
		if errText != "" {
			s.failJobVisualizations(j, errText)
		}
		status := "done"
		var errPtr *string
		if errText != "" {
			status = "error"
			errPtr = &errText
		}
		_, _ = s.pool.Exec(context.Background(), `UPDATE dashboard_refresh_jobs SET state=$2, error_text=$3, finished_at=now() WHERE id=$1`, j.ID, status, errPtr)
	}()
	// Gather the visualizations and their definitions.
	var dashTitle string
	vizs := []Visualization{}
	if j.DashboardID != nil {
		_ = s.pool.QueryRow(jobCtx, `SELECT title FROM dashboards WHERE id=$1`, *j.DashboardID).Scan(&dashTitle)
		if rows, err := s.pool.Query(jobCtx, `SELECT v.id, v.title, v.chart_type, v.dashboard_id, d.title, v.spec,
			v.layout_x, v.layout_y, v.layout_w, v.layout_h, v.data, v.data_status, v.last_error, v.last_refreshed_at, v.updated_at,
			v.data_contract, v.data_prompt, v.contract_version, v.prompt_version
			FROM visualizations v LEFT JOIN dashboards d ON d.id=v.dashboard_id WHERE v.dashboard_id=$1`, *j.DashboardID); err == nil {
			for rows.Next() {
				if v, err := scanVisualization(rows); err == nil {
					vizs = append(vizs, v)
				}
			}
			rows.Close()
		}
	} else if j.VisualizationID != nil {
		if v, _, ok, err := s.getVisualization(jobCtx, j.OwnerID, *j.VisualizationID); err == nil && ok && v != nil {
			vizs = append(vizs, *v)
		}
	}
	if len(vizs) == 0 {
		errText = "no visualizations to update"
		return
	}
	for _, v := range vizs {
		s.saveAttempts.Delete(v.ID.String())
	}
	payload := map[string]any{"dashboardId": j.DashboardID, "title": dashTitle, "visualizations": []map[string]any{}}
	list := payload["visualizations"].([]map[string]any)
	for _, v := range vizs {
		list = append(list, map[string]any{
			"visualizationId": v.ID, "title": v.Title, "chartType": v.ChartType, "spec": v.Spec,
			"dataContract": v.DataContract, "dataPrompt": v.DataPrompt,
		})
	}
	payload["visualizations"] = list
	raw, _ := json.Marshal(map[string]any{
		"agent": "dashboards-updater", "userId": j.OwnerID, "input": payload, "idempotencyKey": j.ID.String(),
	})
	base := strings.TrimRight(s.cfg.CoreURL, "/") + "/internal/v1/plugins/dashboards"
	req, err := http.NewRequestWithContext(jobCtx, http.MethodPost, base+"/agent-runs", bytes.NewReader(raw))
	if err != nil {
		errText = err.Error()
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		errText = "core agent-runs: " + err.Error()
		return
	}
	var started struct {
		RunID uuid.UUID `json:"runId"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&started)
	resp.Body.Close()
	if resp.StatusCode >= 400 || started.RunID == uuid.Nil {
		errText = fmt.Sprintf("core agent-runs returned HTTP %d", resp.StatusCode)
		return
	}
	coreRunID = &started.RunID
	_, _ = s.pool.Exec(context.Background(), `UPDATE dashboard_refresh_jobs SET core_run_id=$2 WHERE id=$1`, j.ID, started.RunID)
	status := "queued"
	for jobCtx.Err() == nil {
		req, _ := http.NewRequestWithContext(jobCtx, http.MethodGet, base+"/agent-runs/"+started.RunID.String(), nil)
		req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			break
		}
		var out struct {
			Status  string `json:"status"`
			Summary string `json:"summary"`
			Error   string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		status = out.Status
		if status == "succeeded" || status == "failed" || status == "cancelled" {
			if status != "succeeded" {
				if out.Error != "" {
					errText = out.Error
				} else {
					errText = "dashboards-updater " + status
				}
			}
			break
		}
		select {
		case <-jobCtx.Done():
		case <-time.After(time.Second):
		}
	}
	if jobCtx.Err() != nil && errText == "" {
		errText = "dashboard refresh timed out"
	}
	for _, v := range vizs {
		var st string
		_ = s.pool.QueryRow(context.Background(), `SELECT data_status FROM visualizations WHERE id=$1`, v.ID).Scan(&st)
		if st != "ready" {
			if errText == "" {
				errText = "visualization was not updated by dashboards-updater"
			}
			final := "error"
			if len(v.Data) > 0 && string(v.Data) != "null" {
				final = "stale"
			}
			_, _ = s.pool.Exec(context.Background(), `UPDATE visualizations SET data_status=$2, last_error=$3, updated_at=now() WHERE id=$1`, v.ID, final, errText)
		}
		if refreshed, _, ok, _ := s.getVisualization(context.Background(), j.OwnerID, v.ID); ok && refreshed != nil {
			s.refreshCards(context.Background(), j.OwnerID, refreshed)
		}
		if st != "ready" {
			var recorded int
			_ = s.pool.QueryRow(context.Background(), `SELECT count(*) FROM dashboard_refresh_runs
				WHERE job_run_id=$1 AND visualization_id=$2`, j.ID, v.ID).Scan(&recorded)
			if recorded == 0 {
				s.recordRunForJob(context.Background(), j.ID, v.DashboardID, &v.ID, j.OwnerID,
					refreshRunKind(j.Kind), 1, "failed", "refresh_failed", errText, nil, nil)
			}
		}
	}
	_ = coreRunID
}

// refreshRunKind maps a queued background refresh job to the run kind shown in
// dashboard statistics: dashboard refreshes count as refresh runs, while
// one-off visualization generation counts as chart generations.
func refreshRunKind(jobKind string) string {
	if jobKind == "dashboard" {
		return "dashboard_refresh"
	}
	return "generation"
}

// activeRefreshJob returns the running updater job of a visualization, if any.
func (s *Server) activeRefreshJob(ctx context.Context, owner, vizID uuid.UUID, dashboardID *uuid.UUID) (uuid.UUID, string, bool) {
	var id uuid.UUID
	var kind string
	err := s.pool.QueryRow(ctx, `SELECT id, kind FROM dashboard_refresh_jobs
		WHERE owner_id=$1 AND state='running'
			AND (visualization_id=$2 OR (visualization_id IS NULL AND dashboard_id=$3))
		ORDER BY started_at DESC NULLS LAST LIMIT 1`, owner, vizID, dashboardID).Scan(&id, &kind)
	if err != nil {
		return uuid.Nil, "generation", false
	}
	return id, refreshRunKind(kind), true
}

// nextDispatcher runs the wake-up loop of the plugin process.
func (s *Server) runDispatcherLoop(ctx context.Context) {
	go s.reconcileCards(ctx)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		_ = s.ensureDispatcherJob(ctx)
		// Create the due queue rows even when the core job tick is late.
		if err := s.dispatchDue(ctx); err != nil {
			slog.WarnContext(ctx, "dashboards dispatch tick", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// saveUpdaterData validates and stores one visualization payload submitted by dashboards-updater.
func (s *Server) saveUpdaterData(ctx context.Context, uid uuid.UUID, raw json.RawMessage) (string, bool) {
	var in struct {
		VisualizationID string          `json:"visualizationId"`
		Data            json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &in); err != nil || in.VisualizationID == "" {
		return "visualizationId and data are required", true
	}
	id, err := uuid.Parse(in.VisualizationID)
	if err != nil {
		return "visualizationId must be a UUID", true
	}
	v, owner, ok, err := s.getVisualization(ctx, uid, id)
	if err != nil || !ok || v == nil {
		return "visualization not found", true
	}
	if !owner {
		return "the service agent may only update the owner's visualization", true
	}
	jobID, runKind, _ := s.activeRefreshJob(ctx, uid, id, v.DashboardID)
	if err := validateData(v.DataContract, in.Data, v.ChartType); err != nil {
		n := 1
		if cur, ok := s.saveAttempts.Load(id.String()); ok {
			if c, ok := cur.(int); ok {
				n = c + 1
			}
		}
		s.saveAttempts.Store(id.String(), n)
		s.recordRunForJob(ctx, jobID, v.DashboardID, &id, uid, runKind, n, "failed", "validation_failed", err.Error(), nil, nil)
		if n >= 3 {
			_, _ = s.pool.Exec(ctx, `UPDATE visualizations SET data_status=CASE WHEN data IS NULL THEN 'error' ELSE 'stale' END,
				last_error=$2, updated_at=now() WHERE id=$1`, id, err.Error())
			return fmt.Sprintf("validation failed (%d/3 attempts, limit reached): %s", n, err.Error()), true
		}
		return fmt.Sprintf("validation failed (%d/3): %s", n, err.Error()), true
	}
	_, err = s.pool.Exec(ctx, `UPDATE visualizations SET data=$2, data_status='ready', last_error=NULL,
		last_refreshed_at=now(), updated_at=now() WHERE id=$1`, id, in.Data)
	if err != nil {
		return "could not store data", true
	}
	s.saveAttempts.Delete(id.String())
	s.recordRunForJob(ctx, jobID, v.DashboardID, &id, uid, runKind, 1, "ok", "", "", nil, nil)
	if refreshed, _, ok, _ := s.getVisualization(ctx, uid, id); ok && refreshed != nil {
		s.refreshCards(ctx, uid, refreshed)
	}
	return `{"ok":true}`, false
}
