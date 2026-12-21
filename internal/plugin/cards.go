package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// FTR.NAB.DSH-0002: plugin chat cards. The card payload is embedded in the
// chat message so nabu-web renders it; the plugin updates cards in place.

func cardPayload(v *Visualization) map[string]any {
	return map[string]any{
		"visualizationId": v.ID, "title": v.Title, "chartType": v.ChartType,
		"spec": v.Spec, "data": v.Data, "dataStatus": v.DataStatus,
		"lastError": v.LastError, "dashboardId": v.DashboardID,
		"dashboardTitle": v.DashboardTitle, "deleted": false,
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

func (s *Server) upsertCard(ctx context.Context, uid, conv, vizID uuid.UUID, payload map[string]any) (uuid.UUID, error) {
	if s.cfg.CoreURL == "" || s.cfg.Secret == "" || conv == uuid.Nil {
		return uuid.Nil, nil
	}
	body, _ := json.Marshal(map[string]any{
		"userId": uid, "conversationId": conv, "cardId": vizID.String(),
		"cardKey": "visualization", "payload": payload,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(s.cfg.CoreURL, "/")+"/internal/v1/plugins/dashboards/cards", bytes.NewReader(body))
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
	var out struct {
		MessageID uuid.UUID `json:"messageId"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) != nil {
		return uuid.Nil, fmt.Errorf("core cards: bad answer")
	}
	_, _ = s.pool.Exec(ctx, `INSERT INTO dashboard_cards (visualization_id, conversation_id, core_message_id)
		VALUES ($1,$2,$3) ON CONFLICT (visualization_id, conversation_id) DO UPDATE SET core_message_id=EXCLUDED.core_message_id, updated_at=now()`,
		vizID, conv, out.MessageID)
	return out.MessageID, nil
}

// syncCard attaches/updates a visualization card in the current chat conversation.
func (s *Server) syncCard(ctx context.Context, uid uuid.UUID, v *Visualization) {
	conv := conversationOf(ctx)
	if conv == uuid.Nil || v == nil {
		return
	}
	_, _ = s.upsertCard(ctx, uid, conv, v.ID, cardPayload(v))
}

// refreshCards updates every card of the visualization in the user's chats.
func (s *Server) refreshCards(ctx context.Context, uid uuid.UUID, v *Visualization) {
	if v == nil || s.cfg.CoreURL == "" || s.cfg.Secret == "" {
		return
	}
	rows, err := s.pool.Query(ctx, `SELECT conversation_id FROM dashboard_cards WHERE visualization_id=$1`, v.ID)
	if err != nil {
		return
	}
	var convs []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if rows.Scan(&id) == nil {
			convs = append(convs, id)
		}
	}
	rows.Close()
	for _, conv := range convs {
		_, _ = s.upsertCard(ctx, uid, conv, v.ID, cardPayload(v))
	}
}
