package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type jobRequest struct {
	JobID      uuid.UUID       `json:"jobId"`
	RunID      uuid.UUID       `json:"runId"`
	Kind       string          `json:"kind"`
	Payload    json.RawMessage `json:"payload"`
	UserID     *uuid.UUID      `json:"userId"`
	LeaseUntil *time.Time      `json:"leaseUntil"`
}

// JobHTTP executes one scheduled idempotent job (FTR.NAB.PLG-0001 R7,
// FTR.NAB.DSH-0001 R4). Only dashboards.refresh exists in the stub; it checks
// the lease and records the run without touching dashboard data.
func (s *Server) JobHTTP(w http.ResponseWriter, r *http.Request) {
	kind := chi.URLParam(r, "kind")
	if kind != "dashboards.refresh" {
		s.jobsErr.Add(1)
		errJSON(w, http.StatusNotFound, "unknown_job_kind", "the dashboards plugin does not declare this job kind")
		return
	}
	var in jobRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		s.jobsErr.Add(1)
		errJSON(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}
	if in.Kind != "" && in.Kind != kind {
		s.jobsErr.Add(1)
		errJSON(w, http.StatusUnprocessableEntity, "kind_mismatch", "the job kind does not match the endpoint")
		return
	}
	if in.RunID == uuid.Nil {
		s.jobsErr.Add(1)
		errJSON(w, http.StatusUnprocessableEntity, "run_required", "runId is required")
		return
	}
	if in.LeaseUntil == nil {
		s.jobsErr.Add(1)
		errJSON(w, http.StatusUnprocessableEntity, "lease_required", "leaseUntil is required")
		return
	}
	if !in.LeaseUntil.After(time.Now()) {
		s.jobsErr.Add(1)
		errJSON(w, http.StatusConflict, "lease_expired", "the job lease has expired")
		return
	}
	ctx := r.Context()
	var userID *uuid.UUID
	if in.UserID != nil && *in.UserID != uuid.Nil {
		userID = in.UserID
	}
	// Idempotency by runId: a retry of the same run leaves one row and answers
	// the same success (FTR.NAB.PLG-0001 R7).
	tag, err := s.pool.Exec(ctx, `INSERT INTO dashboard_job_runs (run_id, job_id, user_id, kind)
		VALUES ($1,$2,$3,$4) ON CONFLICT (run_id) DO NOTHING`, in.RunID, in.JobID, userID, kind)
	if err != nil {
		s.jobsErr.Add(1)
		errJSON(w, http.StatusInternalServerError, "job_record_failed", "could not record the job run")
		return
	}
	if tag.RowsAffected() == 0 {
		writeJSON(w, map[string]any{"result": "ok"})
		return
	}
	// FTR.NAB.DSH-0002 R9: a real dashboard refresh walks its visualizations;
	// an empty payload keeps the stub idempotency check for old tests/jobs.
	if userID != nil && len(in.Payload) > 0 {
		var payload struct {
			DashboardID uuid.UUID `json:"dashboardId"`
		}
		if json.Unmarshal(in.Payload, &payload) == nil && payload.DashboardID != uuid.Nil {
			if _, err := s.pool.Exec(ctx, `UPDATE dashboard_job_runs SET state='running' WHERE run_id=$1`, in.RunID); err == nil {
				if err := s.refreshDashboard(ctx, *userID, payload.DashboardID, in.RunID, "dashboard_refresh"); err != nil {
					_, _ = s.pool.Exec(context.Background(), `UPDATE dashboard_job_runs SET state='error', finished_at=now() WHERE run_id=$1`, in.RunID)
					s.jobsErr.Add(1)
					errJSON(w, http.StatusInternalServerError, "job_failed", err.Error())
					return
				}
				_, _ = s.pool.Exec(ctx, `UPDATE dashboard_job_runs SET state='ok', finished_at=now() WHERE run_id=$1`, in.RunID)
			}
		}
	}
	s.jobsOK.Add(1)
	writeJSON(w, map[string]any{"result": "ok"})
}

type lifecycleEvent struct {
	EventID string     `json:"eventId"`
	Type    string     `json:"type"`
	UserID  uuid.UUID  `json:"userId"`
	At      time.Time  `json:"at"`
	PurgeAt *time.Time `json:"purgeAfter,omitempty"`
}

const (
	eventArchived = "user.archived"
	eventRestored = "user.restored"
	eventPurged   = "user.purged"
)

// EventsHTTP receives lifecycle events from nabu-core idempotently
// (FTR.NAB.PLG-0001 R8, FTR.NAB.DSH-0001 R5). Archive and restore keep every
// row; only user.purged removes the records of the user.
func (s *Server) EventsHTTP(w http.ResponseWriter, r *http.Request) {
	var in lifecycleEvent
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		errJSON(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}
	if in.EventID == "" {
		errJSON(w, http.StatusUnprocessableEntity, "event_id_required", "eventId is required")
		return
	}
	if in.UserID == uuid.Nil {
		errJSON(w, http.StatusUnprocessableEntity, "user_required", "userId is required")
		return
	}
	switch in.Type {
	case eventArchived, eventRestored, eventPurged, "access.changed", "plugin.disabled", "plugin.enabled":
	default:
		errJSON(w, http.StatusUnprocessableEntity, "unknown_event", "unknown lifecycle event")
		return
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		errJSON(w, http.StatusInternalServerError, "event_failed", "could not store the event")
		return
	}
	defer tx.Rollback(r.Context())
	tag, err := tx.Exec(r.Context(), `INSERT INTO dashboard_events (event_id, type, user_id)
		VALUES ($1,$2,$3) ON CONFLICT (event_id) DO NOTHING`, in.EventID, in.Type, in.UserID)
	if err != nil {
		errJSON(w, http.StatusInternalServerError, "event_failed", "could not store the event")
		return
	}
	if tag.RowsAffected() == 0 {
		writeJSON(w, map[string]any{"ok": true})
		return
	}
	if err := applyLifecycle(r.Context(), tx, in); err != nil {
		errJSON(w, http.StatusInternalServerError, "event_failed", "could not apply the event")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		errJSON(w, http.StatusInternalServerError, "event_failed", "could not commit the event")
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func applyLifecycle(ctx context.Context, tx pgx.Tx, in lifecycleEvent) error {
	switch in.Type {
	case eventArchived:
		_, err := tx.Exec(ctx, `INSERT INTO dashboard_user_state (user_id, archived_at) VALUES ($1, now())
			ON CONFLICT (user_id) DO UPDATE SET archived_at=now(), updated_at=now()`, in.UserID)
		return err
	case eventRestored:
		_, err := tx.Exec(ctx, `INSERT INTO dashboard_user_state (user_id, archived_at) VALUES ($1, NULL)
			ON CONFLICT (user_id) DO UPDATE SET archived_at=NULL, updated_at=now()`, in.UserID)
		return err
	case eventPurged:
		if _, err := tx.Exec(ctx, `DELETE FROM dashboard_job_runs WHERE user_id=$1`, in.UserID); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM dashboard_messages WHERE user_id=$1`,
			`DELETE FROM dashboard_chats WHERE user_id=$1`,
			`DELETE FROM dashboard_refresh_runs WHERE owner_id=$1`,
			`DELETE FROM dashboard_shares WHERE dashboard_id IN (SELECT id FROM dashboards WHERE owner_id=$1)`,
			`DELETE FROM visualizations WHERE owner_id=$1`,
			`DELETE FROM dashboards WHERE owner_id=$1`,
		} {
			if _, err := tx.Exec(ctx, q, in.UserID); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `DELETE FROM dashboard_user_state WHERE user_id=$1`, in.UserID)
		return err
	}
	return nil
}
