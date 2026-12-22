package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// FTR.NAB.DSH-0002: plugin chat cards. The card payload is embedded in the
// chat message so nabu-web renders it; the plugin updates cards in place only
// until the first final result, then freezes the snapshot.

func cardPayload(v *Visualization) map[string]any {
	final := v.DataStatus == "ready" || v.DataStatus == "error" || v.DataStatus == "stale"
	return map[string]any{
		"visualizationId": v.ID, "title": v.Title, "chartType": v.ChartType,
		"spec": v.Spec, "data": v.Data, "dataStatus": v.DataStatus,
		"lastError": v.LastError, "dashboardId": v.DashboardID,
		"dashboardTitle": v.DashboardTitle, "lastRefreshedAt": v.LastRefreshed,
		"updatedAt": v.UpdatedAt, "finalized": final, "deleted": false,
	}
}

func conversationOf(ctx context.Context) uuid.UUID {
	c := claimsFrom(ctx)
	if c == nil || c.Conv == "" {
		return uuid.Nil
	}
	id, _ := uuid.Parse(c.Conv)
	return id
}

type coreCardResult struct {
	MessageID      uuid.UUID `json:"messageId"`
	ConversationID uuid.UUID `json:"conversationId"`
	Created        bool      `json:"created"`
	Items          []struct {
		MessageID      uuid.UUID `json:"messageId"`
		ConversationID uuid.UUID `json:"conversationId"`
	} `json:"items"`
}

// upsertCard creates/updates a card in conv. With conv == uuid.Nil it updates
// the user's existing cards by cardId (fallback for cards without a binding).
func (s *Server) upsertCard(ctx context.Context, uid, conv, vizID uuid.UUID, payload map[string]any, final bool) (uuid.UUID, error) {
	if s.cfg.CoreURL == "" || s.cfg.Secret == "" {
		return uuid.Nil, nil
	}
	body := map[string]any{
		"userId": uid, "cardId": vizID.String(),
		"cardKey": "visualization", "payload": payload,
	}
	if conv != uuid.Nil {
		body["conversationId"] = conv
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(s.cfg.CoreURL, "/")+"/internal/v1/plugins/dashboards/cards", bytes.NewReader(raw))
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
		return uuid.Nil, fmt.Errorf("core cards returned HTTP %d", resp.StatusCode)
	}
	var out coreCardResult
	if json.NewDecoder(resp.Body).Decode(&out) != nil {
		return uuid.Nil, fmt.Errorf("core cards: bad answer")
	}
	record := func(convID, msgID uuid.UUID) {
		if convID == uuid.Nil || msgID == uuid.Nil {
			return
		}
		var err error
		if final {
			_, err = s.pool.Exec(ctx, `INSERT INTO dashboard_cards (visualization_id, conversation_id, core_message_id, finalized_at)
				VALUES ($1,$2,$3,now()) ON CONFLICT (visualization_id, conversation_id) DO UPDATE
				SET core_message_id=EXCLUDED.core_message_id, finalized_at=COALESCE(dashboard_cards.finalized_at, now()), updated_at=now()`,
				vizID, convID, msgID)
		} else {
			_, err = s.pool.Exec(ctx, `INSERT INTO dashboard_cards (visualization_id, conversation_id, core_message_id)
				VALUES ($1,$2,$3) ON CONFLICT (visualization_id, conversation_id) DO UPDATE
				SET core_message_id=EXCLUDED.core_message_id, updated_at=now()`, vizID, convID, msgID)
		}
		if err != nil {
			slog.WarnContext(ctx, "store dashboard card binding", "visualization", vizID, "conversation", convID, "err", err)
		}
	}
	if conv != uuid.Nil {
		record(conv, out.MessageID)
		return out.MessageID, nil
	}
	for _, it := range out.Items {
		record(it.ConversationID, it.MessageID)
	}
	if out.MessageID != uuid.Nil {
		record(out.ConversationID, out.MessageID)
		return out.MessageID, nil
	}
	return uuid.Nil, nil
}

// syncCard attaches/updates a visualization card in the current chat
// conversation unless the first final snapshot is already frozen.
func (s *Server) syncCard(ctx context.Context, uid uuid.UUID, v *Visualization) {
	conv := conversationOf(ctx)
	if conv == uuid.Nil || v == nil {
		return
	}
	var finalizedAt *time.Time
	err := s.pool.QueryRow(ctx, `SELECT finalized_at FROM dashboard_cards WHERE visualization_id=$1 AND conversation_id=$2`, v.ID, conv).Scan(&finalizedAt)
	if err == nil && finalizedAt != nil {
		return
	}
	final := v.DataStatus == "ready" || v.DataStatus == "error" || v.DataStatus == "stale"
	if _, err := s.upsertCard(ctx, uid, conv, v.ID, cardPayload(v), final); err != nil {
		slog.WarnContext(ctx, "sync dashboard card", "visualization", v.ID, "err", err)
	}
}

// refreshCards updates every not-yet-final card of the visualization and
// falls back to updating old cards by cardId when no binding exists.
func (s *Server) refreshCards(ctx context.Context, uid uuid.UUID, v *Visualization) {
	if v == nil || s.cfg.CoreURL == "" || s.cfg.Secret == "" {
		return
	}
	final := v.DataStatus == "ready" || v.DataStatus == "error" || v.DataStatus == "stale"
	rows, err := s.pool.Query(ctx, `SELECT conversation_id FROM dashboard_cards WHERE visualization_id=$1 AND finalized_at IS NULL`, v.ID)
	if err != nil {
		slog.WarnContext(ctx, "read dashboard cards", "visualization", v.ID, "err", err)
	}
	var convs []uuid.UUID
	if rows != nil {
		for rows.Next() {
			var id uuid.UUID
			if rows.Scan(&id) == nil {
				convs = append(convs, id)
			}
		}
		rows.Close()
	}
	for _, conv := range convs {
		if _, err := s.upsertCard(ctx, uid, conv, v.ID, cardPayload(v), final); err != nil {
			slog.WarnContext(ctx, "refresh dashboard card", "visualization", v.ID, "conversation", conv, "err", err)
		}
	}
	// No binding rows: older cards lived only in core. Update them once by cardId.
	if len(convs) == 0 {
		if _, err := s.upsertCard(ctx, uid, uuid.Nil, v.ID, cardPayload(v), final); err != nil {
			slog.WarnContext(ctx, "refresh dashboard card by id", "visualization", v.ID, "err", err)
		}
	}
}

// reconcileCards heals cards created before the binding table existed.
func (s *Server) reconcileCards(ctx context.Context) {
	rows, err := s.pool.Query(ctx, `SELECT id, owner_id FROM visualizations
		WHERE data_status IN ('ready','error','stale') ORDER BY updated_at DESC LIMIT 200`)
	if err != nil {
		return
	}
	type item struct{ id, owner uuid.UUID }
	var list []item
	for rows.Next() {
		var it item
		if rows.Scan(&it.id, &it.owner) == nil {
			list = append(list, it)
		}
	}
	rows.Close()
	for _, it := range list {
		if ctx.Err() != nil {
			return
		}
		if v, _, ok, err := s.getVisualization(ctx, it.owner, it.id); err == nil && ok && v != nil {
			s.refreshCards(ctx, it.owner, v)
		}
	}
}
