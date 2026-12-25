package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"regexp"
)

// FTR.NAB.DSH-0002: dashboards, standalone visualizations and their settings.

type ModelChoice struct {
	ConnectionID string `json:"connectionId"`
	Model        string `json:"model"`
}

type Settings struct {
	DefaultModel            *ModelChoice `json:"defaultModel"`
	AvailableIntervals      []string     `json:"availableIntervals"`
	DefaultInterval         string       `json:"defaultInterval"`
	ThinkingOff             bool         `json:"thinkingOff"`
	ParallelDashboards      int          `json:"parallelDashboards"`
	DashboardTimeoutMinutes int          `json:"dashboardTimeoutMinutes"`
	DispatcherJobID         string       `json:"dispatcherJobId,omitempty"`
}

var allIntervals = []string{"1h", "1d", "1w"}

func defaultSettings() Settings {
	return Settings{AvailableIntervals: []string{"1h", "1d", "1w"}, DefaultInterval: "1d", ParallelDashboards: 10, DashboardTimeoutMinutes: 5}
}

type Share struct {
	ID    uuid.UUID `json:"id"`
	Title string    `json:"title,omitempty"`
}

type Dashboard struct {
	ID              uuid.UUID    `json:"id"`
	Title           string       `json:"title"`
	OwnerID         uuid.UUID    `json:"ownerId"`
	RefreshInterval string       `json:"refreshInterval"`
	Model           *ModelChoice `json:"model"`
	SharedWithGroup *Share       `json:"sharedWithGroup"`
	Status          string       `json:"status"`
	LastError       string       `json:"lastError,omitempty"`
	UpdatedAt       time.Time    `json:"updatedAt"`
}

type Layout struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

type layoutItem struct {
	VisualizationID uuid.UUID `json:"visualizationId"`
	X               int       `json:"x"`
	Y               int       `json:"y"`
	W               int       `json:"w"`
	H               int       `json:"h"`
}

type Visualization struct {
	ID             uuid.UUID       `json:"id"`
	Title          string          `json:"title"`
	ChartType      string          `json:"chartType"`
	DashboardID    *uuid.UUID      `json:"dashboardId"`
	DashboardTitle *string         `json:"dashboardTitle,omitempty"`
	Spec           json.RawMessage `json:"spec"`
	Layout         Layout          `json:"layout"`
	Data           json.RawMessage `json:"data,omitempty"`
	DataStatus     string          `json:"dataStatus"`
	LastError      *string         `json:"lastError,omitempty"`
	LastRefreshed  *time.Time      `json:"lastRefreshedAt,omitempty"`
	UpdatedAt      time.Time       `json:"updatedAt"`
	DataContract   json.RawMessage `json:"dataContract,omitempty"`
	DataPrompt     string          `json:"dataPrompt,omitempty"`
	ContractVer    int             `json:"contractVersion,omitempty"`
	PromptVer      int             `json:"promptVersion,omitempty"`
}

type DashboardRun struct {
	ID              uuid.UUID  `json:"id"`
	DashboardID     *uuid.UUID `json:"dashboardId"`
	VisualizationID *uuid.UUID `json:"visualizationId"`
	Kind            string     `json:"kind"`
	Status          string     `json:"status"`
	Attempt         int        `json:"attempt"`
	ErrorText       *string    `json:"errorText,omitempty"`
	StartedAt       time.Time  `json:"startedAt"`
	FinishedAt      *time.Time `json:"finishedAt,omitempty"`
}

func currentUser(ctx context.Context) (uuid.UUID, error) {
	c := claimsFrom(ctx)
	if c == nil || c.Uid == "" {
		return uuid.Nil, fmt.Errorf("no user")
	}
	return uuid.Parse(c.Uid)
}

func hasAdmin(ctx context.Context) bool {
	c := claimsFrom(ctx)
	if c == nil {
		return false
	}
	for _, s := range c.Scope {
		if s == "admin" {
			return true
		}
	}
	return false
}

func (s *Server) settings(ctx context.Context) (Settings, error) {
	st := defaultSettings()
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT value FROM plugin_settings WHERE key='dashboards'`).Scan(&raw)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return st, err
	}
	if err == nil {
		if e := json.Unmarshal(raw, &st); e != nil {
			return st, e
		}
	}
	if len(st.AvailableIntervals) == 0 {
		st.AvailableIntervals = append([]string(nil), allIntervals...)
	}
	if st.DefaultInterval == "" || !contains(st.AvailableIntervals, st.DefaultInterval) {
		st.DefaultInterval = st.AvailableIntervals[0]
	}
	if st.ParallelDashboards <= 0 {
		st.ParallelDashboards = 10
	}
	if st.DashboardTimeoutMinutes <= 0 {
		st.DashboardTimeoutMinutes = 5
	}
	return st, nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func validInterval(st Settings, v string) bool { return contains(st.AvailableIntervals, v) }

func (s *Server) saveSettings(ctx context.Context, st Settings) error {
	raw, _ := json.Marshal(st)
	_, err := s.pool.Exec(ctx, `INSERT INTO plugin_settings (key, value, updated_at) VALUES ('dashboards', $1, now())
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value, updated_at=now()`, raw)
	return err
}

func (s *Server) canAccessDashboard(ctx context.Context, uid uuid.UUID, id uuid.UUID) (owner bool, ok bool, err error) {
	var ownerID uuid.UUID
	var groupID *uuid.UUID
	err = s.pool.QueryRow(ctx, `SELECT d.owner_id, sh.group_id FROM dashboards d
		LEFT JOIN dashboard_shares sh ON sh.dashboard_id=d.id WHERE d.id=$1`, id).Scan(&ownerID, &groupID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if ownerID == uid {
		return true, true, nil
	}
	if groupID != nil {
		// Group membership is verified by the core when it is configured; the
		// gateway JWT already proves the user is allowed to use the plugin.
		if ok, _ := s.userInGroup(ctx, uid, *groupID); ok {
			return false, true, nil
		}
	}
	return false, false, nil
}

func (s *Server) userInGroup(ctx context.Context, uid, groupID uuid.UUID) (bool, error) {
	if s.cfg.CoreURL == "" || s.cfg.Secret == "" {
		return false, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(s.cfg.CoreURL, "/")+"/internal/v1/plugins/dashboards/users/"+uid.String()+"/groups", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return false, nil
	}
	var out struct {
		Groups []struct {
			ID         uuid.UUID `json:"id"`
			IsAllUsers bool      `json:"isAllUsers"`
		} `json:"groups"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false, err
	}
	for _, g := range out.Groups {
		if g.ID == groupID && !g.IsAllUsers {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) dashboardStatus(ctx context.Context, id uuid.UUID) (string, string) {
	var status string
	var errText *string
	err := s.pool.QueryRow(ctx, `SELECT
		CASE WHEN count(*) FILTER (WHERE data_status='error') > 0 THEN 'error'
		     WHEN count(*) FILTER (WHERE data_status='stale') > 0 THEN 'warning'
		     WHEN count(*) = 0 THEN 'empty' ELSE 'ok' END,
		(SELECT last_error FROM visualizations v2 WHERE v2.dashboard_id=$1 AND v2.data_status IN ('error','stale')
			AND v2.last_error IS NOT NULL ORDER BY updated_at DESC LIMIT 1)
		FROM visualizations WHERE dashboard_id=$1`, id).Scan(&status, &errText)
	if err != nil {
		return "ok", ""
	}
	if errText != nil {
		return status, *errText
	}
	return status, ""
}

func (s *Server) listDashboards(ctx context.Context, uid uuid.UUID) ([]Dashboard, error) {
	rows, err := s.pool.Query(ctx, `SELECT d.id, d.title, d.owner_id, d.refresh_interval, d.model_connection_id::text, d.model,
		sh.group_id, d.updated_at
		FROM dashboards d LEFT JOIN dashboard_shares sh ON sh.dashboard_id=d.id
		WHERE d.owner_id=$1 OR sh.group_id IS NOT NULL ORDER BY d.updated_at DESC`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Dashboard{}
	for rows.Next() {
		var d Dashboard
		var conn, model, group *string
		if err := rows.Scan(&d.ID, &d.Title, &d.OwnerID, &d.RefreshInterval, &conn, &model, &group, &d.UpdatedAt); err != nil {
			return nil, err
		}
		if conn != nil && model != nil {
			d.Model = &ModelChoice{ConnectionID: *conn, Model: *model}
		}
		if group != nil {
			gid, err := uuid.Parse(*group)
			if err == nil {
				d.SharedWithGroup = &Share{ID: gid}
			}
		}
		if d.OwnerID != uid {
			_, ok, err := s.canAccessDashboard(ctx, uid, d.ID)
			if err != nil || !ok {
				continue
			}
		}
		d.Status, d.LastError = s.dashboardStatus(ctx, d.ID)
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Server) getDashboard(ctx context.Context, uid, id uuid.UUID) (*Dashboard, []Visualization, bool, error) {
	owner, ok, err := s.canAccessDashboard(ctx, uid, id)
	if err != nil || !ok {
		return nil, nil, false, err
	}
	var d Dashboard
	var conn, model, group *string
	err = s.pool.QueryRow(ctx, `SELECT d.id, d.title, d.owner_id, d.refresh_interval, d.model_connection_id::text, d.model, sh.group_id, d.updated_at
		FROM dashboards d LEFT JOIN dashboard_shares sh ON sh.dashboard_id=d.id WHERE d.id=$1`, id).
		Scan(&d.ID, &d.Title, &d.OwnerID, &d.RefreshInterval, &conn, &model, &group, &d.UpdatedAt)
	if err != nil {
		return nil, nil, false, err
	}
	if conn != nil && model != nil {
		d.Model = &ModelChoice{ConnectionID: *conn, Model: *model}
	}
	if group != nil {
		if gid, err := uuid.Parse(*group); err == nil {
			d.SharedWithGroup = &Share{ID: gid}
		}
	}
	d.Status, d.LastError = s.dashboardStatus(ctx, id)
	vizs, err := s.dashboardVisualizations(ctx, uid, id, owner)
	if err != nil {
		return nil, nil, false, err
	}
	s.normalizeLayouts(ctx, id, vizs)
	return &d, vizs, owner, nil
}

// normalizeLayouts packs overlapping cards of old dashboards into free grid
// cells while keeping their order, sizes and every non-overlapping layout.
func (s *Server) normalizeLayouts(ctx context.Context, dashboardID uuid.UUID, vizs []Visualization) {
	if len(vizs) < 2 {
		return
	}
	overlapping := false
	for i := 0; i < len(vizs) && !overlapping; i++ {
		for j := i + 1; j < len(vizs); j++ {
			a, b := vizs[i].Layout, vizs[j].Layout
			if a.X < b.X+b.W && a.X+a.W > b.X && a.Y < b.Y+b.H && a.Y+a.H > b.Y {
				overlapping = true
				break
			}
		}
	}
	if !overlapping {
		return
	}
	occupied := map[[2]int]bool{}
	for i := range vizs {
		v := &vizs[i]
		w := v.Layout.W
		if w < 1 {
			w = 1
		}
		if w > 12 {
			w = 12
		}
		h := v.Layout.H
		if h < 1 {
			h = 1
		}
		placed := false
		for y := 0; !placed; y++ {
			for x := 0; x+w <= 12; x++ {
				free := true
				for dx := 0; dx < w && free; dx++ {
					for dy := 0; dy < h; dy++ {
						if occupied[[2]int{x + dx, y + dy}] {
							free = false
							break
						}
					}
				}
				if !free {
					continue
				}
				for dx := 0; dx < w; dx++ {
					for dy := 0; dy < h; dy++ {
						occupied[[2]int{x + dx, y + dy}] = true
					}
				}
				if v.Layout.X != x || v.Layout.Y != y || v.Layout.W != w || v.Layout.H != h {
					v.Layout.X, v.Layout.Y, v.Layout.W, v.Layout.H = x, y, w, h
					_, _ = s.pool.Exec(ctx, `UPDATE visualizations SET layout_x=$2, layout_y=$3, layout_w=$4, layout_h=$5, updated_at=now()
						WHERE id=$1 AND dashboard_id=$6`, v.ID, x, y, w, h, dashboardID)
				}
				placed = true
				break
			}
		}
	}
}

func (s *Server) dashboardVisualizations(ctx context.Context, uid, dashboardID uuid.UUID, owner bool) ([]Visualization, error) {
	rows, err := s.pool.Query(ctx, `SELECT v.id, v.title, v.chart_type, v.dashboard_id, d.title, v.spec,
		v.layout_x, v.layout_y, v.layout_w, v.layout_h, v.data, v.data_status, v.last_error, v.last_refreshed_at, v.updated_at,
		CASE WHEN $2 THEN v.data_contract ELSE NULL END, CASE WHEN $2 THEN v.data_prompt ELSE '' END,
		CASE WHEN $2 THEN v.contract_version ELSE 0 END, CASE WHEN $2 THEN v.prompt_version ELSE 0 END
		FROM visualizations v LEFT JOIN dashboards d ON d.id=v.dashboard_id
		WHERE v.dashboard_id=$1 ORDER BY v.layout_y, v.layout_x, v.created_at`, dashboardID, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Visualization{}
	for rows.Next() {
		v, err := scanVisualization(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

type rowScanner interface{ Scan(dest ...any) error }

func scanVisualization(row rowScanner) (Visualization, error) {
	var v Visualization
	var dashID *uuid.UUID
	var dashTitle, lastErr *string
	var lastRef *time.Time
	if err := row.Scan(&v.ID, &v.Title, &v.ChartType, &dashID, &dashTitle, &v.Spec,
		&v.Layout.X, &v.Layout.Y, &v.Layout.W, &v.Layout.H, &v.Data, &v.DataStatus, &lastErr, &lastRef, &v.UpdatedAt,
		&v.DataContract, &v.DataPrompt, &v.ContractVer, &v.PromptVer); err != nil {
		return v, err
	}
	v.DashboardID = dashID
	v.DashboardTitle = dashTitle
	v.LastError = lastErr
	v.LastRefreshed = lastRef
	return v, nil
}

func (s *Server) getVisualization(ctx context.Context, uid, id uuid.UUID) (*Visualization, bool, bool, error) {
	var ownerID uuid.UUID
	var dashID *uuid.UUID
	err := s.pool.QueryRow(ctx, `SELECT owner_id, dashboard_id FROM visualizations WHERE id=$1`, id).Scan(&ownerID, &dashID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, false, nil
	}
	if err != nil {
		return nil, false, false, err
	}
	owner := ownerID == uid
	if !owner {
		if dashID == nil {
			return nil, false, false, nil
		}
		_, ok, err := s.canAccessDashboard(ctx, uid, *dashID)
		if err != nil || !ok {
			return nil, false, false, err
		}
	}
	v, err := scanVisualization(s.pool.QueryRow(ctx, `SELECT v.id, v.title, v.chart_type, v.dashboard_id, d.title, v.spec,
		v.layout_x, v.layout_y, v.layout_w, v.layout_h, v.data, v.data_status, v.last_error, v.last_refreshed_at, v.updated_at,
		CASE WHEN $2 THEN v.data_contract ELSE NULL END, CASE WHEN $2 THEN v.data_prompt ELSE '' END,
		CASE WHEN $2 THEN v.contract_version ELSE 0 END, CASE WHEN $2 THEN v.prompt_version ELSE 0 END
		FROM visualizations v LEFT JOIN dashboards d ON d.id=v.dashboard_id WHERE v.id=$1`, id, owner))
	if err != nil {
		return nil, false, false, err
	}
	return &v, owner, true, nil
}

var chartTypes = map[string]bool{"bar": true, "stacked_bar": true, "percent_stacked_bar": true, "line": true, "area": true, "stacked_area": true, "pie": true, "scatter": true, "kpi": true, "candlestick": true, "waterfall": true}

func validateChartSpec(chartType string, spec json.RawMessage) error {
	if !chartTypes[chartType] {
		return badCode(http.StatusUnprocessableEntity, "invalid_chart_spec", "unsupported chart type")
	}
	if len(spec) == 0 {
		spec = json.RawMessage(`{}`)
	}
	var obj map[string]any
	if err := json.Unmarshal(spec, &obj); err != nil {
		return badCode(http.StatusUnprocessableEntity, "invalid_chart_spec", "spec must be a JSON object")
	}
	return nil
}

func validateContract(contract json.RawMessage) error {
	if len(bytes.TrimSpace(contract)) == 0 {
		return badCode(http.StatusUnprocessableEntity, "invalid_contract", "dataContract is required")
	}
	var obj map[string]any
	if err := json.Unmarshal(contract, &obj); err != nil {
		return badCode(http.StatusUnprocessableEntity, "invalid_contract", "dataContract must be a JSON object")
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(contract))
	if err != nil {
		return badCode(http.StatusUnprocessableEntity, "invalid_contract", "dataContract is not valid JSON: "+err.Error())
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("inline://contract.json", doc); err != nil {
		return badCode(http.StatusUnprocessableEntity, "invalid_contract", err.Error())
	}
	if _, err := c.Compile("inline://contract.json"); err != nil {
		return badCode(http.StatusUnprocessableEntity, "invalid_contract", "dataContract is not a valid JSON Schema: "+err.Error())
	}
	return nil
}

func validateData(contract json.RawMessage, data json.RawMessage, chartTypes ...string) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return errors.New("data is empty")
	}
	if len(data) > 512*1024 {
		return fmt.Errorf("data exceeds 512 KiB")
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(contract))
	if err != nil {
		return fmt.Errorf("invalid contract: %w", err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("inline://contract.json", doc); err != nil {
		return err
	}
	schema, err := c.Compile("inline://contract.json")
	if err != nil {
		return fmt.Errorf("invalid contract: %w", err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("data is not valid JSON: %w", err)
	}
	if err := schema.Validate(inst); err != nil {
		return fmt.Errorf("data does not match contract: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil || obj == nil {
		return fmt.Errorf("data must be a JSON object")
	}
	chartType := "bar"
	if len(chartTypes) > 0 && chartTypes[0] != "" {
		chartType = chartTypes[0]
	}
	return validateDatavizData(chartType, obj)
}

// validateDatavizData checks that the data can be rendered by DatavizChart:
// labels and series for charts (series[].values or series[].candles), value for
// a KPI. Empty arrays are allowed when the contract permits an empty result.
func validateDatavizData(chartType string, obj map[string]any) error {
	require := func(key string) ([]any, error) {
		raw, ok := obj[key]
		if !ok {
			return nil, fmt.Errorf("data must contain %q (DatavizData format: labels and series, or value for kpi)", key)
		}
		arr, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("data.%s must be an array", key)
		}
		return arr, nil
	}
	if chartType == "kpi" {
		if _, ok := obj["value"]; !ok {
			return fmt.Errorf("kpi data must contain \"value\"")
		}
		return nil
	}
	labels, err := require("labels")
	if err != nil {
		return err
	}
	series, err := require("series")
	if err != nil {
		return err
	}
	if len(series) > 8 {
		return fmt.Errorf("too many series: %d (at most 8)", len(series))
	}
	for i, raw := range series {
		m, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("series %d must be an object", i+1)
		}
		if chartType == "candlestick" {
			candles, ok := m["candles"].([]any)
			if !ok {
				return fmt.Errorf("series %d must contain candles array (DatavizData format: series[].candles)", i+1)
			}
			if len(candles) > 2000 {
				return fmt.Errorf("series %d has %d points (at most 2000)", i+1, len(candles))
			}
			for j, c := range candles {
				candle, ok := c.(map[string]any)
				if !ok {
					return fmt.Errorf("series %d candle %d must be an object", i+1, j+1)
				}
				for _, k := range []string{"open", "high", "low", "close"} {
					v, ok := candle[k].(float64)
					if !ok || v != v {
						return fmt.Errorf("series %d candle %d must contain numeric %s", i+1, j+1, k)
					}
				}
			}
			if len(labels) > 0 && len(candles) > 0 && len(labels) != len(candles) {
				return fmt.Errorf("series %d has %d candles for %d labels", i+1, len(candles), len(labels))
			}
			continue
		}
		vals, ok := m["values"].([]any)
		if !ok {
			return fmt.Errorf("series %d must contain values array (DatavizData format: series[].values)", i+1)
		}
		if len(vals) > 2000 {
			return fmt.Errorf("series %d has %d points (at most 2000)", i+1, len(vals))
		}
		for j, v := range vals {
			if chartType == "scatter" {
				point, ok := v.([]any)
				if !ok || len(point) != 2 {
					return fmt.Errorf("series %d point %d must be [x, y]", i+1, j+1)
				}
				for _, n := range point {
					if _, ok := n.(float64); !ok {
						return fmt.Errorf("series %d point %d must be numeric [x, y]", i+1, j+1)
					}
				}
			} else if v != nil {
				if _, ok := v.(float64); !ok {
					return fmt.Errorf("series %d value %d must be a number or null", i+1, j+1)
				}
			}
		}
		if chartType != "scatter" && len(labels) > 0 && len(vals) > 0 && len(labels) != len(vals) {
			return fmt.Errorf("series %d has %d values for %d labels", i+1, len(vals), len(labels))
		}
	}
	if chartType == "waterfall" {
		if raw, ok := obj["total"]; ok && raw != nil {
			if _, ok := raw.(float64); !ok {
				return fmt.Errorf("data.total must be a number")
			}
		}
		if raw, ok := obj["totalLabel"]; ok && raw != nil {
			if _, ok := raw.(string); !ok {
				return fmt.Errorf("data.totalLabel must be a string")
			}
		}
	}
	return nil
}

// validateVisualizationContract ensures the JSON Schema describes the canonical
// DatavizData shape for the chart type.
func validateVisualizationContract(chartType string, contract json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(contract, &obj); err != nil {
		return badCode(http.StatusUnprocessableEntity, "invalid_contract", "dataContract must be a JSON object")
	}
	props, _ := obj["properties"].(map[string]any)
	req := map[string]bool{}
	if arr, ok := obj["required"].([]any); ok {
		for _, raw := range arr {
			if name, ok := raw.(string); ok {
				req[name] = true
			}
		}
	}
	need := []string{"labels", "series"}
	if chartType == "kpi" {
		need = []string{"value"}
	}
	for _, key := range need {
		if _, ok := props[key]; !ok {
			return badCode(http.StatusUnprocessableEntity, "invalid_contract", fmt.Sprintf("dataContract must describe DatavizData: missing property %q", key))
		}
		if !req[key] {
			return badCode(http.StatusUnprocessableEntity, "invalid_contract", fmt.Sprintf("dataContract must require %q", key))
		}
	}
	return nil
}

var fencedJSON = regexp.MustCompile("(?s)```(?:json)?\\s*(.*?)\\s*```")

func extractJSON(text string) json.RawMessage {
	t := strings.TrimSpace(text)
	if m := fencedJSON.FindStringSubmatch(t); len(m) == 2 {
		t = strings.TrimSpace(m[1])
	}
	if t != "" && t[0] != '{' && t[0] != '[' {
		if i := strings.IndexAny(t, "{[ "); i >= 0 {
			t = t[i:]
		}
	}
	if j := strings.LastIndexAny(t, "}]"); j >= 0 && j+1 < len(t) {
		t = t[:j+1]
	}
	return json.RawMessage(t)
}

func (s *Server) createDashboard(ctx context.Context, uid uuid.UUID, title string, interval *string, model *ModelChoice) (*Dashboard, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, badCode(http.StatusUnprocessableEntity, "invalid_title", "title is required")
	}
	st, err := s.settings(ctx)
	if err != nil {
		return nil, err
	}
	iv := st.DefaultInterval
	if interval != nil && *interval != "" {
		if !validInterval(st, *interval) {
			return nil, badCode(http.StatusUnprocessableEntity, "invalid_interval", "interval is not available")
		}
		iv = *interval
	}
	_ = model
	var id uuid.UUID
	tz := s.ownerTimezone(ctx, uid)
	err = s.pool.QueryRow(ctx, `INSERT INTO dashboards (owner_id, title, refresh_interval, owner_timezone)
		VALUES ($1,$2,$3,$4) RETURNING id`, uid, title, iv, tz).Scan(&id)
	if err != nil {
		return nil, err
	}
	d, _, _, err := s.getDashboard(ctx, uid, id)
	if err == nil {
		_ = s.rescheduleDashboard(ctx, *d)
	}
	return d, err
}

func (s *Server) updateDashboard(ctx context.Context, uid, id uuid.UUID, body map[string]json.RawMessage) (*Dashboard, error) {
	owner, ok, err := s.canAccessDashboard(ctx, uid, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
	}
	if !owner {
		return nil, badCode(http.StatusForbidden, "dashboard_read_only", "only the owner can change the dashboard")
	}
	st, err := s.settings(ctx)
	if err != nil {
		return nil, err
	}
	var title *string
	var interval *string
	if raw, ok := body["title"]; ok {
		var t string
		if json.Unmarshal(raw, &t) != nil || strings.TrimSpace(t) == "" {
			return nil, badCode(http.StatusUnprocessableEntity, "invalid_title", "title is required")
		}
		t = strings.TrimSpace(t)
		title = &t
	}
	if raw, ok := body["refreshInterval"]; ok {
		var iv string
		if json.Unmarshal(raw, &iv) != nil || !validInterval(st, iv) {
			return nil, badCode(http.StatusUnprocessableEntity, "invalid_interval", "interval is not available")
		}
		interval = &iv
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if title != nil {
		if _, err := tx.Exec(ctx, `UPDATE dashboards SET title=$2, updated_at=now() WHERE id=$1`, id, *title); err != nil {
			return nil, err
		}
	}
	if interval != nil {
		if _, err := tx.Exec(ctx, `UPDATE dashboards SET refresh_interval=$2, updated_at=now() WHERE id=$1`, id, *interval); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	d, _, _, err := s.getDashboard(ctx, uid, id)
	if err == nil && (interval != nil || title != nil) {
		_ = s.rescheduleDashboard(ctx, *d)
	}
	return d, err
}

func (s *Server) deleteDashboard(ctx context.Context, uid, id uuid.UUID) error {
	owner, ok, err := s.canAccessDashboard(ctx, uid, id)
	if err != nil {
		return err
	}
	if !ok {
		return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
	}
	if !owner {
		return badCode(http.StatusForbidden, "dashboard_read_only", "only the owner can delete the dashboard")
	}
	var jobID *uuid.UUID
	_ = s.pool.QueryRow(ctx, `SELECT core_job_id FROM dashboards WHERE id=$1`, id).Scan(&jobID)
	_, err = s.pool.Exec(ctx, `DELETE FROM dashboards WHERE id=$1`, id)
	if err != nil {
		return err
	}
	_ = jobID
	return nil
}

func (s *Server) setShare(ctx context.Context, uid, id uuid.UUID, groupID *uuid.UUID) error {
	owner, ok, err := s.canAccessDashboard(ctx, uid, id)
	if err != nil || !ok {
		return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
	}
	if !owner {
		return badCode(http.StatusForbidden, "dashboard_read_only", "only the owner can share the dashboard")
	}
	if groupID == nil {
		_, err = s.pool.Exec(ctx, `DELETE FROM dashboard_shares WHERE dashboard_id=$1`, id)
		return err
	}
	if ok, err := s.userInGroup(ctx, uid, *groupID); err == nil && !ok && s.cfg.CoreURL != "" {
		return badCode(http.StatusUnprocessableEntity, "share_group_forbidden", "the group is not available to the user")
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO dashboard_shares (dashboard_id, group_id, created_by) VALUES ($1,$2,$3)
		ON CONFLICT (dashboard_id) DO UPDATE SET group_id=EXCLUDED.group_id, created_by=EXCLUDED.created_by, created_at=now()`, id, *groupID, uid)
	return err
}

func (s *Server) updateLayout(ctx context.Context, uid, id uuid.UUID, items []layoutItem) error {
	owner, ok, err := s.canAccessDashboard(ctx, uid, id)
	if err != nil || !ok {
		return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
	}
	if !owner {
		return badCode(http.StatusForbidden, "dashboard_read_only", "only the owner can change the layout")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	for _, it := range items {
		if it.X < 0 || it.Y < 0 || it.W < 1 || it.W > 12 || it.H < 1 {
			return badCode(http.StatusUnprocessableEntity, "invalid_layout", "invalid layout item")
		}
		if _, err := tx.Exec(ctx, `UPDATE visualizations SET layout_x=$2, layout_y=$3, layout_w=$4, layout_h=$5, updated_at=now()
			WHERE id=$1 AND dashboard_id=$6 AND owner_id=$7`, it.VisualizationID, it.X, it.Y, it.W, it.H, id, uid); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Server) listVisualizations(ctx context.Context, uid uuid.UUID) ([]Visualization, error) {
	rows, err := s.pool.Query(ctx, `SELECT v.id, v.title, v.chart_type, v.dashboard_id, d.title, v.spec,
		v.layout_x, v.layout_y, v.layout_w, v.layout_h, v.data, v.data_status, v.last_error, v.last_refreshed_at, v.updated_at,
		CASE WHEN v.owner_id=$1 THEN v.data_contract ELSE NULL END, CASE WHEN v.owner_id=$1 THEN v.data_prompt ELSE '' END,
		CASE WHEN v.owner_id=$1 THEN v.contract_version ELSE 0 END, CASE WHEN v.owner_id=$1 THEN v.prompt_version ELSE 0 END
		FROM visualizations v LEFT JOIN dashboards d ON d.id=v.dashboard_id
		WHERE v.owner_id=$1 ORDER BY v.updated_at DESC`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Visualization{}
	for rows.Next() {
		v, err := scanVisualization(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Server) createVisualization(ctx context.Context, uid uuid.UUID, in struct {
	Title        string
	ChartType    string
	Spec         json.RawMessage
	DataContract json.RawMessage
	DataPrompt   string
	DashboardID  *uuid.UUID
}) (*Visualization, error) {
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" {
		return nil, badCode(http.StatusUnprocessableEntity, "invalid_title", "title is required")
	}
	if strings.TrimSpace(in.DataPrompt) == "" {
		return nil, badCode(http.StatusUnprocessableEntity, "invalid_prompt", "dataPrompt is required")
	}
	if err := validateChartSpec(in.ChartType, in.Spec); err != nil {
		return nil, err
	}
	if err := validateContract(in.DataContract); err != nil {
		return nil, err
	}
	if err := validateVisualizationContract(in.ChartType, in.DataContract); err != nil {
		return nil, err
	}
	if in.DashboardID != nil {
		owner, ok, err := s.canAccessDashboard(ctx, uid, *in.DashboardID)
		if err != nil || !ok {
			return nil, badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		if !owner {
			return nil, badCode(http.StatusForbidden, "dashboard_read_only", "only the owner can attach")
		}
	}
	if len(in.Spec) == 0 {
		in.Spec = json.RawMessage(`{}`)
	}
	var id uuid.UUID
	err := s.pool.QueryRow(ctx, `INSERT INTO visualizations (owner_id, dashboard_id, title, chart_type, spec, data_contract, data_prompt, data_status,
		layout_x, layout_y, layout_w, layout_h)
		VALUES ($1,$2,$3,$4,$5,$6,$7,'generating',0,
		COALESCE((SELECT max(layout_y + layout_h) FROM visualizations WHERE dashboard_id=$2),0),6,4) RETURNING id`,
		uid, in.DashboardID, in.Title, in.ChartType, in.Spec, in.DataContract, in.DataPrompt).Scan(&id)
	if err != nil {
		return nil, err
	}
	if err := s.enqueueVisualization(uid, id); err != nil {
		msg := "could not queue generation: " + err.Error()
		_, _ = s.pool.Exec(ctx, `UPDATE visualizations SET data_status='error', last_error=$2, updated_at=now() WHERE id=$1`, id, msg)
	} else {
		s.kickDispatch()
	}
	v, _, _, err := s.getVisualization(ctx, uid, id)
	return v, err
}

func (s *Server) updateVisualization(ctx context.Context, uid, id uuid.UUID, body map[string]json.RawMessage) (*Visualization, error) {
	v, owner, ok, err := s.getVisualization(ctx, uid, id)
	if err != nil || !ok {
		return nil, badCode(http.StatusNotFound, "visualization_not_found", "visualization not found")
	}
	if !owner {
		return nil, badCode(http.StatusForbidden, "dashboard_read_only", "only the owner can change the visualization")
	}
	title := v.Title
	chartType := v.ChartType
	spec := v.Spec
	contract := v.DataContract
	prompt := v.DataPrompt
	contractChanged, promptChanged, chartTypeChanged, contractProvided := false, false, false, false
	if raw, ok := body["title"]; ok {
		var t string
		if json.Unmarshal(raw, &t) != nil || strings.TrimSpace(t) == "" {
			return nil, badCode(http.StatusUnprocessableEntity, "invalid_title", "title is required")
		}
		title = strings.TrimSpace(t)
	}
	if raw, ok := body["chartType"]; ok {
		prev := chartType
		if json.Unmarshal(raw, &chartType) != nil || validateChartSpec(chartType, spec) != nil {
			return nil, badCode(http.StatusUnprocessableEntity, "invalid_chart_spec", "unsupported chart type")
		}
		chartTypeChanged = prev != chartType
	}
	if raw, ok := body["spec"]; ok {
		if err := validateChartSpec(chartType, raw); err != nil {
			return nil, err
		}
		spec = raw
	}
	if raw, ok := body["dataContract"]; ok {
		if err := validateContract(raw); err != nil {
			return nil, err
		}
		contractProvided = true
		if !bytes.Equal(bytes.TrimSpace(raw), bytes.TrimSpace(v.DataContract)) {
			contractChanged = true
		}
		contract = raw
	}
	if contractProvided || chartTypeChanged {
		if err := validateVisualizationContract(chartType, contract); err != nil {
			return nil, err
		}
	}
	if raw, ok := body["dataPrompt"]; ok {
		var p string
		if json.Unmarshal(raw, &p) != nil || strings.TrimSpace(p) == "" {
			return nil, badCode(http.StatusUnprocessableEntity, "invalid_prompt", "dataPrompt is required")
		}
		if p != v.DataPrompt {
			promptChanged = true
		}
		prompt = p
	}
	status := v.DataStatus
	if contractChanged || promptChanged {
		status = "generating"
	}
	_, err = s.pool.Exec(ctx, `UPDATE visualizations SET title=$2, chart_type=$3, spec=$4, data_contract=$5, data_prompt=$6,
		contract_version=contract_version + CASE WHEN $7 THEN 1 ELSE 0 END,
		prompt_version=prompt_version + CASE WHEN $8 THEN 1 ELSE 0 END,
		data_status=$9, updated_at=now() WHERE id=$1`, id, title, chartType, spec, contract, prompt, contractChanged, promptChanged, status)
	if err != nil {
		return nil, err
	}
	if contractChanged || promptChanged {
		if err := s.enqueueVisualization(uid, id); err != nil {
			msg := "could not queue generation: " + err.Error()
			_, _ = s.pool.Exec(ctx, `UPDATE visualizations SET data_status='error', last_error=$2, updated_at=now() WHERE id=$1`, id, msg)
		} else {
			s.kickDispatch()
		}
	}
	out, _, _, err := s.getVisualization(ctx, uid, id)
	return out, err
}

func (s *Server) deleteVisualization(ctx context.Context, uid, id uuid.UUID) error {
	_, owner, ok, err := s.getVisualization(ctx, uid, id)
	if err != nil || !ok {
		if err != nil {
			return err
		}
		return badCode(http.StatusNotFound, "visualization_not_found", "visualization not found")
	}
	if !owner {
		return badCode(http.StatusForbidden, "dashboard_read_only", "only the owner can delete the visualization")
	}
	var title string
	_ = s.pool.QueryRow(ctx, `SELECT title FROM visualizations WHERE id=$1`, id).Scan(&title)
	var convs []uuid.UUID
	if rows, err := s.pool.Query(ctx, `SELECT conversation_id FROM dashboard_cards WHERE visualization_id=$1`, id); err == nil {
		for rows.Next() {
			var c uuid.UUID
			if rows.Scan(&c) == nil {
				convs = append(convs, c)
			}
		}
		rows.Close()
	}
	_, err = s.pool.Exec(ctx, `DELETE FROM visualizations WHERE id=$1`, id)
	if err == nil {
		payload := map[string]any{"visualizationId": id, "title": title, "deleted": true, "dataStatus": "error", "finalized": true}
		for _, conv := range convs {
			if _, err := s.upsertCard(ctx, uid, conv, id, payload, true); err != nil {
				slog.WarnContext(ctx, "update deleted dashboard card", "visualization", id, "err", err)
			}
		}
		if len(convs) == 0 {
			_, _ = s.upsertCard(ctx, uid, uuid.Nil, id, payload, true)
		}
	}
	return err
}

func (s *Server) attachVisualization(ctx context.Context, uid, id uuid.UUID, dashboardID *uuid.UUID) (*Visualization, error) {
	v, owner, ok, err := s.getVisualization(ctx, uid, id)
	if err != nil || !ok {
		if err != nil {
			return nil, err
		}
		return nil, badCode(http.StatusNotFound, "visualization_not_found", "visualization not found")
	}
	if !owner {
		return nil, badCode(http.StatusForbidden, "dashboard_read_only", "only the owner can attach")
	}
	if dashboardID != nil {
		o, ok, err := s.canAccessDashboard(ctx, uid, *dashboardID)
		if err != nil || !ok {
			return nil, badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		if !o {
			return nil, badCode(http.StatusForbidden, "dashboard_read_only", "only the owner can attach")
		}
	}
	if dashboardID != nil {
		var maxY int
		_ = s.pool.QueryRow(ctx, `SELECT COALESCE(max(layout_y + layout_h), 0) FROM visualizations WHERE dashboard_id=$1`, *dashboardID).Scan(&maxY)
		_, err = s.pool.Exec(ctx, `UPDATE visualizations SET dashboard_id=$2, layout_x=0, layout_y=$3, layout_w=6, layout_h=4, updated_at=now() WHERE id=$1`, id, *dashboardID, maxY)
	} else {
		_, err = s.pool.Exec(ctx, `UPDATE visualizations SET dashboard_id=NULL, updated_at=now() WHERE id=$1`, id)
	}
	if err != nil {
		return nil, err
	}
	_ = v
	out, _, _, err := s.getVisualization(ctx, uid, id)
	return out, err
}

func (s *Server) runsFor(ctx context.Context, uid uuid.UUID, dashboardID *uuid.UUID) ([]DashboardRun, error) {
	q := `SELECT id, dashboard_id, visualization_id, kind, status, attempt, error_text, started_at, finished_at
		FROM dashboard_refresh_runs WHERE owner_id=$1`
	args := []any{uid}
	if dashboardID != nil {
		q += ` AND dashboard_id=$2`
		args = append(args, *dashboardID)
	}
	q += ` ORDER BY started_at DESC LIMIT 100`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DashboardRun{}
	for rows.Next() {
		var r DashboardRun
		if err := rows.Scan(&r.ID, &r.DashboardID, &r.VisualizationID, &r.Kind, &r.Status, &r.Attempt, &r.ErrorText, &r.StartedAt, &r.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ─── HTTP ───────────────────────────────────────────────────────────

func (s *Server) registerDashboardRoutes(r chi.Router) {
	handled := func(fn func(w http.ResponseWriter, r *http.Request) error) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if err := fn(w, r); err != nil {
				writeErr(w, err)
			}
		}
	}
	r.Get("/groups", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, err := currentUser(r.Context())
		if err != nil {
			return errUnauthorized
		}
		groups := []map[string]any{}
		if s.cfg.CoreURL != "" && s.cfg.Secret != "" {
			req, err := http.NewRequestWithContext(r.Context(), http.MethodGet,
				strings.TrimRight(s.cfg.CoreURL, "/")+"/internal/v1/plugins/dashboards/users/"+uid.String()+"/groups", nil)
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
			resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
			if err == nil {
				defer resp.Body.Close()
				if resp.StatusCode < 400 {
					var out struct {
						Groups []map[string]any `json:"groups"`
					}
					if json.NewDecoder(resp.Body).Decode(&out) == nil {
						for _, g := range out.Groups {
							if all, _ := g["isAllUsers"].(bool); !all {
								groups = append(groups, g)
							}
						}
					}
				}
			}
		}
		writeJSON(w, map[string]any{"items": groups})
		return nil
	}))
	r.Get("/dashboards", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, err := currentUser(r.Context())
		if err != nil {
			return errUnauthorized
		}
		list, err := s.listDashboards(r.Context(), uid)
		if err != nil {
			return err
		}
		writeJSON(w, map[string]any{"items": list})
		return nil
	}))
	r.Post("/dashboards", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, err := currentUser(r.Context())
		if err != nil {
			return errUnauthorized
		}
		var in struct {
			Title           string       `json:"title"`
			RefreshInterval *string      `json:"refreshInterval"`
			Model           *ModelChoice `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			return badCode(http.StatusBadRequest, "invalid_json", "invalid JSON body")
		}
		d, err := s.createDashboard(r.Context(), uid, in.Title, in.RefreshInterval, in.Model)
		if err != nil {
			return err
		}
		writeJSONStatus(w, http.StatusCreated, d)
		return nil
	}))
	r.Get("/dashboards/{id}", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, err := currentUser(r.Context())
		if err != nil {
			return errUnauthorized
		}
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		d, vs, owner, err := s.getDashboard(r.Context(), uid, id)
		if err != nil {
			return err
		}
		if d == nil {
			return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		writeJSON(w, map[string]any{"dashboard": d, "visualizations": vs, "permissions": map[string]any{
			"canEdit": owner, "canRefresh": owner, "canManageSharing": owner,
		}})
		return nil
	}))
	r.Patch("/dashboards/{id}", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return badCode(http.StatusBadRequest, "invalid_json", "invalid JSON body")
		}
		d, err := s.updateDashboard(r.Context(), uid, id, body)
		if err != nil {
			return err
		}
		writeJSON(w, d)
		return nil
	}))
	r.Delete("/dashboards/{id}", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		if err := s.deleteDashboard(r.Context(), uid, id); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	r.Put("/dashboards/{id}/share", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		var in struct {
			GroupID *string `json:"groupId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			return badCode(http.StatusBadRequest, "invalid_json", "invalid JSON body")
		}
		var gid *uuid.UUID
		if in.GroupID != nil && strings.TrimSpace(*in.GroupID) != "" {
			g, err := uuid.Parse(*in.GroupID)
			if err != nil {
				return badCode(http.StatusUnprocessableEntity, "share_group_forbidden", "groupId must be a UUID")
			}
			if isAllUsersGroup(*in.GroupID) {
				return badCode(http.StatusUnprocessableEntity, "share_group_forbidden", "all users group is not allowed")
			}
			gid = &g
		}
		if err := s.setShare(r.Context(), uid, id, gid); err != nil {
			return err
		}
		d, _, _, err := s.getDashboard(r.Context(), uid, id)
		if err != nil {
			return err
		}
		writeJSON(w, d)
		return nil
	}))
	r.Put("/dashboards/{id}/layout", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		var in struct {
			Items []layoutItem `json:"items"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			return badCode(http.StatusBadRequest, "invalid_json", "invalid JSON body")
		}
		if err := s.updateLayout(r.Context(), uid, id, in.Items); err != nil {
			return err
		}
		writeJSON(w, map[string]any{"ok": true})
		return nil
	}))
	r.Post("/dashboards/{id}/refresh", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		owner, ok, err := s.canAccessDashboard(r.Context(), uid, id)
		if err != nil || !ok {
			return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		if !owner {
			return badCode(http.StatusForbidden, "dashboard_read_only", "only the owner can refresh")
		}
		if err := s.enqueueDashboard(uid, id); err != nil {
			return err
		}
		s.kickDispatch()
		writeJSONStatus(w, http.StatusAccepted, map[string]any{"status": "running"})
		return nil
	}))
	r.Get("/dashboards/{id}/runs", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		_, ok, err := s.canAccessDashboard(r.Context(), uid, id)
		if err != nil || !ok {
			return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		runs, err := s.runsFor(r.Context(), uid, &id)
		if err != nil {
			return err
		}
		writeJSON(w, map[string]any{"items": runs})
		return nil
	}))
	r.Get("/visualizations", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		items, err := s.listVisualizations(r.Context(), uid)
		if err != nil {
			return err
		}
		writeJSON(w, map[string]any{"items": items})
		return nil
	}))
	r.Get("/visualizations/{id}", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "visualization_not_found", "visualization not found")
		}
		v, _, ok, err := s.getVisualization(r.Context(), uid, id)
		if err != nil {
			return err
		}
		if !ok {
			return badCode(http.StatusNotFound, "visualization_not_found", "visualization not found")
		}
		writeJSON(w, v)
		return nil
	}))
	r.Post("/visualizations", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		var in struct {
			Title        string          `json:"title"`
			ChartType    string          `json:"chartType"`
			Spec         json.RawMessage `json:"spec"`
			DataContract json.RawMessage `json:"dataContract"`
			DataPrompt   string          `json:"dataPrompt"`
			DashboardID  *uuid.UUID      `json:"dashboardId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			return badCode(http.StatusBadRequest, "invalid_json", "invalid JSON body")
		}
		v, err := s.createVisualization(r.Context(), uid, struct {
			Title        string
			ChartType    string
			Spec         json.RawMessage
			DataContract json.RawMessage
			DataPrompt   string
			DashboardID  *uuid.UUID
		}{in.Title, in.ChartType, in.Spec, in.DataContract, in.DataPrompt, in.DashboardID})
		if err != nil {
			return err
		}
		writeJSONStatus(w, http.StatusCreated, v)
		return nil
	}))
	r.Patch("/visualizations/{id}", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "visualization_not_found", "visualization not found")
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return badCode(http.StatusBadRequest, "invalid_json", "invalid JSON body")
		}
		v, err := s.updateVisualization(r.Context(), uid, id, body)
		if err != nil {
			return err
		}
		writeJSON(w, v)
		return nil
	}))
	r.Delete("/visualizations/{id}", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "visualization_not_found", "visualization not found")
		}
		if err := s.deleteVisualization(r.Context(), uid, id); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	r.Put("/visualizations/{id}/dashboard", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "visualization_not_found", "visualization not found")
		}
		var in struct {
			DashboardID *string `json:"dashboardId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			return badCode(http.StatusBadRequest, "invalid_json", "invalid JSON body")
		}
		var did *uuid.UUID
		if in.DashboardID != nil && strings.TrimSpace(*in.DashboardID) != "" {
			d, err := uuid.Parse(*in.DashboardID)
			if err != nil {
				return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
			}
			did = &d
		}
		v, err := s.attachVisualization(r.Context(), uid, id, did)
		if err != nil {
			return err
		}
		writeJSON(w, v)
		return nil
	}))
	r.Post("/visualizations/{id}/refresh", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "visualization_not_found", "visualization not found")
		}
		v, owner, ok, err := s.getVisualization(r.Context(), uid, id)
		if err != nil || !ok {
			return badCode(http.StatusNotFound, "visualization_not_found", "visualization not found")
		}
		if !owner {
			return badCode(http.StatusForbidden, "dashboard_read_only", "only the owner can refresh")
		}
		if v.DashboardID == nil {
			return badCode(http.StatusConflict, "visualization_frozen", "standalone visualization data is generated once")
		}
		if err := s.enqueueVisualization(uid, id); err != nil {
			return err
		}
		s.kickDispatch()
		writeJSONStatus(w, http.StatusAccepted, map[string]any{"status": "running"})
		return nil
	}))
	r.Get("/visualizations/{id}/runs", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "visualization_not_found", "visualization not found")
		}
		rows, err := s.pool.Query(r.Context(), `SELECT id, dashboard_id, visualization_id, kind, status, attempt, error_text, started_at, finished_at
			FROM dashboard_refresh_runs WHERE owner_id=$1 AND visualization_id=$2 ORDER BY started_at DESC LIMIT 50`, uid, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		out := []DashboardRun{}
		for rows.Next() {
			var r DashboardRun
			if err := rows.Scan(&r.ID, &r.DashboardID, &r.VisualizationID, &r.Kind, &r.Status, &r.Attempt, &r.ErrorText, &r.StartedAt, &r.FinishedAt); err != nil {
				return err
			}
			out = append(out, r)
		}
		writeJSON(w, map[string]any{"items": out})
		return nil
	}))
	r.Get("/chat/{id}/messages", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		if _, ok, err := s.canAccessDashboard(r.Context(), uid, id); err != nil || !ok {
			return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		status, data, err := s.dashboardChatMessages(r.Context(), uid, id, r.URL.RawQuery)
		if err != nil {
			return err
		}
		writeRawJSON(w, status, data)
		return nil
	}))
	r.Post("/chat/{id}/messages", handled(func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := currentUser(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		if _, ok, err := s.canAccessDashboard(r.Context(), uid, id); err != nil || !ok {
			return badCode(http.StatusNotFound, "dashboard_not_found", "dashboard not found")
		}
		var in struct {
			Text          string   `json:"text"`
			AttachmentIDs []string `json:"attachmentIds"`
			Voice         bool     `json:"voice"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || (strings.TrimSpace(in.Text) == "" && len(in.AttachmentIDs) == 0) {
			return badCode(http.StatusUnprocessableEntity, "invalid_text", "text is required")
		}
		status, data, err := s.sendDashboardChatMessage(r.Context(), uid, id, in.Text, in.AttachmentIDs, in.Voice)
		if err != nil {
			return err
		}
		writeRawJSON(w, status, data)
		return nil
	}))
}

var errUnauthorized = badCode(http.StatusUnauthorized, "unauthorized", "user is required")
var errForbidden = badCode(http.StatusForbidden, "forbidden", "forbidden")

func isAllUsersGroup(s string) bool {
	return s == "all" || s == "00000000-0000-0000-0000-000000000000" || strings.EqualFold(s, "all-users")
}

type httpErr struct {
	status int
	code   string
	msg    string
}

func (e *httpErr) Error() string   { return e.msg }
func (e *httpErr) StatusCode() int { return e.status }
func (e *httpErr) ErrorCode() string {
	if e.code != "" {
		return e.code
	}
	return "invalid_request"
}

func badCode(status int, code, msg string) error {
	return &httpErr{status: status, code: code, msg: msg}
}

func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	code := "internal_error"
	if e, ok := err.(*httpErr); ok {
		status, code = e.status, e.code
	} else if errors.Is(err, errUnauthorized) {
		status, code = http.StatusUnauthorized, "unauthorized"
	}
	msg := err.Error()
	if status == http.StatusInternalServerError {
		msg = "internal error"
	}
	writeJSONStatus(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg}})
}

var _ = io.EOF
var _ = errors.New
