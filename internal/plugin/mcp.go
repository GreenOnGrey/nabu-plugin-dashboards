package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
)

func mcpSchema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func dashboardToolDefs() []map[string]any {
	return []map[string]any{
		{"name": "dashboard_list", "description": "List dashboards available to the user (own and shared).", "inputSchema": mcpSchema(map[string]any{}), "annotations": map[string]any{"readOnlyHint": true}},
		{"name": "dashboard_get", "description": "Get a dashboard or visualization with settings, chart spec, contract/prompt (owner only), data and errors.", "annotations": map[string]any{"readOnlyHint": true}, "inputSchema": mcpSchema(map[string]any{
			"dashboardId":     map[string]any{"type": "string"},
			"visualizationId": map[string]any{"type": "string"},
		})},
		{"name": "dashboard_create", "description": "Create an empty dashboard. Call only when the user explicitly asks to create a dashboard.", "inputSchema": mcpSchema(map[string]any{
			"title":           map[string]any{"type": "string"},
			"refreshInterval": map[string]any{"type": "string", "enum": []string{"1h", "1d", "1w"}},
		}, "title")},
		{"name": "dashboard_update", "description": "Update dashboard title, refresh interval, model, or sharing group id (group 'all users' is forbidden).", "inputSchema": mcpSchema(map[string]any{
			"dashboardId":     map[string]any{"type": "string"},
			"title":           map[string]any{"type": "string"},
			"refreshInterval": map[string]any{"type": "string", "enum": []string{"1h", "1d", "1w"}},
			"model": map[string]any{"type": "object", "properties": map[string]any{
				"connectionId": map[string]any{"type": "string"}, "model": map[string]any{"type": "string"},
			}},
			"shareGroupId": map[string]any{"type": "string", "description": "Group UUID or empty string to remove sharing"},
		}, "dashboardId")},
		{"name": "dashboard_delete", "description": "Delete a dashboard; its visualizations become standalone.", "inputSchema": mcpSchema(map[string]any{"dashboardId": map[string]any{"type": "string"}}, "dashboardId")},
		{"name": "dashboard_visualization_create", "description": "Create a dataviz visualization (chart or KPI) with chartType, spec, JSON Schema dataContract and dataPrompt. Starts background data generation and shows the visualization as a live card in the current chat conversation. Leave dashboardId empty for a standalone visualization; create a dashboard or attach to one only when the user explicitly asks. Never create a dashboard just to show a chart. dataContract must describe DatavizData: required labels (string array) and series (array of {name?, values: number[]}; candlestick uses candles), or required value for kpi. For pie use labels plus one series values, never row objects. For waterfall values are the starting bar followed by signed deltas; put the final absolute total in top-level total (and totalLabel) and allow it in the contract instead of adding it to labels/series.", "inputSchema": mcpSchema(map[string]any{
			"title":        map[string]any{"type": "string"},
			"chartType":    map[string]any{"type": "string", "enum": []string{"bar", "stacked_bar", "percent_stacked_bar", "line", "area", "stacked_area", "pie", "scatter", "kpi", "candlestick", "waterfall"}},
			"spec":         map[string]any{"type": "object"},
			"dataContract": map[string]any{"type": "object", "description": "JSON Schema requiring labels and series (or value for kpi)"},
			"dataPrompt":   map[string]any{"type": "string"},
			"dashboardId":  map[string]any{"type": "string"},
		}, "title", "chartType", "dataContract", "dataPrompt")},
		{"name": "dashboard_visualization_update", "description": "Update visualization title, chart type, spec, contract or prompt. Changing contract or prompt regenerates data. dataContract must keep the DatavizData shape: labels and series (or value for kpi). For waterfall put the final absolute total in top-level total (and totalLabel), not in labels/series.", "inputSchema": mcpSchema(map[string]any{
			"visualizationId": map[string]any{"type": "string"},
			"title":           map[string]any{"type": "string"},
			"chartType":       map[string]any{"type": "string"},
			"spec":            map[string]any{"type": "object"},
			"dataContract":    map[string]any{"type": "object"},
			"dataPrompt":      map[string]any{"type": "string"},
		}, "visualizationId")},
		{"name": "dashboard_visualization_delete", "description": "Delete a visualization permanently.", "inputSchema": mcpSchema(map[string]any{"visualizationId": map[string]any{"type": "string"}}, "visualizationId")},
		{"name": "dashboard_visualization_attach", "description": "Attach a visualization to a dashboard or detach it with dashboardId null.", "inputSchema": mcpSchema(map[string]any{
			"visualizationId": map[string]any{"type": "string"},
			"dashboardId":     map[string]any{"type": "string", "nullable": true},
		}, "visualizationId")},
		{"name": "dashboard_layout_update", "description": "Update widget positions/sizes on a 12-column grid.", "inputSchema": mcpSchema(map[string]any{
			"dashboardId": map[string]any{"type": "string"},
			"items": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{
				"visualizationId": map[string]any{"type": "string"},
				"x":               map[string]any{"type": "integer"}, "y": map[string]any{"type": "integer"},
				"w": map[string]any{"type": "integer"}, "h": map[string]any{"type": "integer"},
			}}},
		}, "dashboardId", "items")},
		{"name": "dashboard_refresh", "description": "Start a manual refresh of a dashboard or a visualization.", "inputSchema": mcpSchema(map[string]any{
			"dashboardId": map[string]any{"type": "string"}, "visualizationId": map[string]any{"type": "string"},
		})},
		{"name": "dashboard_data_get", "description": "Read current data and contract of a visualization.", "annotations": map[string]any{"readOnlyHint": true}, "inputSchema": mcpSchema(map[string]any{"visualizationId": map[string]any{"type": "string"}}, "visualizationId")},
	}
}

func (s *Server) MCPHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{
			"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "parse error"},
		})
		return
	}
	result := any(nil)
	switch req.Method {
	case "initialize":
		result = map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "nabu-plugin-dashboards", "version": versionOr(s.cfg.Version)},
		}
	case "tools/list":
		if hasScope(r.Context(), "service") {
			result = map[string]any{"tools": []map[string]any{{
				"name": "dashboard_data_save", "readOnlyHint": false,
				"description": "Validate and save the JSON data for one dashboard visualization. The data must be in DatavizData format: {labels: string[], series: [{name?, values: number[]}]} for charts (candlestick uses candles), or {value: ...} for kpi; row-shaped objects are rejected. On a validation error the call is rejected with details; fix the data and call again (at most 3 rejections per chart).",
				"inputSchema": mcpSchema(map[string]any{
					"visualizationId": map[string]any{"type": "string"},
					"data":            map[string]any{"description": "JSON data in DatavizData format matching the visualization dataContract"},
				}, "visualizationId", "data"),
			}}}
		} else {
			result = map[string]any{"tools": dashboardToolDefs()}
		}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		_ = json.Unmarshal(req.Params, &p)
		text, isErr := s.callDashboardTool(r, p.Name, p.Arguments)
		result = map[string]any{
			"content": []map[string]string{{"type": "text", "text": text}},
			"isError": isErr,
		}
	case "ping":
		result = map[string]any{}
	default:
		writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
		return
	}
	if req.ID == nil {
		req.ID = json.RawMessage(`null`)
	}
	writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}

func jsonText(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func (s *Server) callDashboardTool(r *http.Request, name string, args json.RawMessage) (string, bool) {
	ctx := r.Context()
	uid, err := currentUser(ctx)
	if err != nil {
		return "user is required", true
	}
	if hasScope(ctx, "service") {
		if name != "dashboard_data_save" {
			return "tool is not available to the dashboards-updater service agent", true
		}
		return s.saveUpdaterData(ctx, uid, args)
	}
	// refresh/generation runs are read-only for dashboard mutations.
	for _, scope := range func() []string {
		if c := claimsFrom(ctx); c != nil {
			return c.Scope
		}
		return nil
	}() {
		if scope == "plugin_run" && strings.HasPrefix(name, "dashboard_visualization_") && name != "dashboard_visualization_create" ||
			scope == "plugin_run" && (name == "dashboard_create" || name == "dashboard_update" || name == "dashboard_delete" || name == "dashboard_layout_update") {
			return "mutation tools are disabled during background data generation", true
		}
	}
	var a map[string]json.RawMessage
	if len(args) > 0 {
		_ = json.Unmarshal(args, &a)
	}
	str := func(k string) string {
		var v string
		if raw, ok := a[k]; ok {
			_ = json.Unmarshal(raw, &v)
		}
		return strings.TrimSpace(v)
	}
	switch name {
	case "dashboard_list":
		list, err := s.listDashboards(ctx, uid)
		if err != nil {
			return err.Error(), true
		}
		return jsonText(map[string]any{"items": list}), false
	case "dashboard_get":
		if vid := str("visualizationId"); vid != "" {
			id, err := uuid.Parse(vid)
			if err != nil {
				return "invalid visualizationId", true
			}
			v, _, ok, err := s.getVisualization(ctx, uid, id)
			if err != nil || !ok {
				return "visualization not found", true
			}
			return jsonText(v), false
		}
		id, err := uuid.Parse(str("dashboardId"))
		if err != nil {
			return "invalid dashboardId", true
		}
		d, vs, owner, err := s.getDashboard(ctx, uid, id)
		if err != nil || d == nil {
			return "dashboard not found", true
		}
		return jsonText(map[string]any{"dashboard": d, "visualizations": vs, "canEdit": owner}), false
	case "dashboard_create":
		var in struct {
			Title           string  `json:"title"`
			RefreshInterval *string `json:"refreshInterval"`
		}
		_ = json.Unmarshal(args, &in)
		d, err := s.createDashboard(ctx, uid, in.Title, in.RefreshInterval, nil)
		if err != nil {
			return err.Error(), true
		}
		return jsonText(d), false
	case "dashboard_update":
		id, err := uuid.Parse(str("dashboardId"))
		if err != nil {
			return "invalid dashboardId", true
		}
		body := map[string]json.RawMessage{}
		for _, k := range []string{"title", "refreshInterval", "model"} {
			if raw, ok := a[k]; ok {
				body[k] = raw
			}
		}
		if raw, ok := a["shareGroupId"]; ok {
			var gid string
			_ = json.Unmarshal(raw, &gid)
			gid = strings.TrimSpace(gid)
			if gid == "" {
				if err := s.setShare(ctx, uid, id, nil); err != nil {
					return err.Error(), true
				}
			} else {
				g, err := uuid.Parse(gid)
				if err != nil || isAllUsersGroup(gid) {
					return "invalid or forbidden group", true
				}
				if err := s.setShare(ctx, uid, id, &g); err != nil {
					return err.Error(), true
				}
			}
		}
		if len(body) > 0 {
			if _, err := s.updateDashboard(ctx, uid, id, body); err != nil {
				return err.Error(), true
			}
		}
		d, _, _, err := s.getDashboard(ctx, uid, id)
		if err != nil || d == nil {
			return "dashboard not found", true
		}
		return jsonText(d), false
	case "dashboard_delete":
		id, err := uuid.Parse(str("dashboardId"))
		if err != nil {
			return "invalid dashboardId", true
		}
		if err := s.deleteDashboard(ctx, uid, id); err != nil {
			return err.Error(), true
		}
		return `{"ok":true}`, false
	case "dashboard_visualization_create":
		var in struct {
			Title        string          `json:"title"`
			ChartType    string          `json:"chartType"`
			Spec         json.RawMessage `json:"spec"`
			DataContract json.RawMessage `json:"dataContract"`
			DataPrompt   string          `json:"dataPrompt"`
			DashboardID  *string         `json:"dashboardId"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "invalid arguments", true
		}
		var did *uuid.UUID
		if in.DashboardID != nil && strings.TrimSpace(*in.DashboardID) != "" {
			d, err := uuid.Parse(*in.DashboardID)
			if err != nil {
				return "invalid dashboardId", true
			}
			did = &d
		}
		v, err := s.createVisualization(ctx, uid, struct {
			Title        string
			ChartType    string
			Spec         json.RawMessage
			DataContract json.RawMessage
			DataPrompt   string
			DashboardID  *uuid.UUID
		}{in.Title, in.ChartType, in.Spec, in.DataContract, in.DataPrompt, did})
		if err != nil {
			return err.Error(), true
		}
		s.syncCard(ctx, uid, v)
		return jsonText(map[string]any{"visualizationId": v.ID, "status": "generating"}), false
	case "dashboard_visualization_update":
		id, err := uuid.Parse(str("visualizationId"))
		if err != nil {
			return "invalid visualizationId", true
		}
		body := map[string]json.RawMessage{}
		for _, k := range []string{"title", "chartType", "spec", "dataContract", "dataPrompt"} {
			if raw, ok := a[k]; ok {
				body[k] = raw
			}
		}
		v, err := s.updateVisualization(ctx, uid, id, body)
		if err != nil {
			return err.Error(), true
		}
		s.syncCard(ctx, uid, v)
		return jsonText(v), false
	case "dashboard_visualization_delete":
		id, err := uuid.Parse(str("visualizationId"))
		if err != nil {
			return "invalid visualizationId", true
		}
		if err := s.deleteVisualization(ctx, uid, id); err != nil {
			return err.Error(), true
		}
		return `{"ok":true}`, false
	case "dashboard_visualization_attach":
		id, err := uuid.Parse(str("visualizationId"))
		if err != nil {
			return "invalid visualizationId", true
		}
		var did *uuid.UUID
		if raw, ok := a["dashboardId"]; ok {
			var s string
			_ = json.Unmarshal(raw, &s)
			if strings.TrimSpace(s) != "" {
				d, err := uuid.Parse(s)
				if err != nil {
					return "invalid dashboardId", true
				}
				did = &d
			}
		}
		v, err := s.attachVisualization(ctx, uid, id, did)
		if err != nil {
			return err.Error(), true
		}
		return jsonText(v), false
	case "dashboard_layout_update":
		var in struct {
			DashboardID string       `json:"dashboardId"`
			Items       []layoutItem `json:"items"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "invalid arguments", true
		}
		did, err := uuid.Parse(in.DashboardID)
		if err != nil {
			return "invalid dashboardId", true
		}
		if err := s.updateLayout(ctx, uid, did, in.Items); err != nil {
			return err.Error(), true
		}
		return `{"ok":true}`, false
	case "dashboard_refresh":
		if vid := str("visualizationId"); vid != "" {
			id, err := uuid.Parse(vid)
			if err != nil {
				return "invalid visualizationId", true
			}
			v, owner, ok, err := s.getVisualization(ctx, uid, id)
			if err != nil || !ok {
				return "visualization not found", true
			}
			if !owner {
				return "only the owner can refresh", true
			}
			if v.DashboardID == nil {
				return "standalone visualization data is generated once and cannot be refreshed", true
			}
			go s.generateVisualization(context.Background(), uid, id, "manual_visualization")
			return `{"status":"running"}`, false
		}
		id, err := uuid.Parse(str("dashboardId"))
		if err != nil {
			return "invalid dashboardId", true
		}
		owner, ok, err := s.canAccessDashboard(ctx, uid, id)
		if err != nil || !ok {
			return "dashboard not found", true
		}
		if !owner {
			return "only the owner can refresh", true
		}
		runID, err := s.startDashboardRefresh(ctx, uid, id, "manual_dashboard", uuid.Nil)
		if err != nil {
			return err.Error(), true
		}
		return jsonText(map[string]any{"id": runID, "status": "running"}), false
	case "dashboard_data_get":
		id, err := uuid.Parse(str("visualizationId"))
		if err != nil {
			return "invalid visualizationId", true
		}
		v, _, ok, err := s.getVisualization(ctx, uid, id)
		if err != nil || !ok {
			return "visualization not found", true
		}
		return jsonText(v), false
	}
	return "unknown tool " + name, true
}

var _ = fmt.Sprintf

func hasScope(ctx context.Context, scope string) bool {
	c := claimsFrom(ctx)
	if c == nil {
		return false
	}
	for _, s := range c.Scope {
		if s == scope {
			return true
		}
	}
	return false
}
