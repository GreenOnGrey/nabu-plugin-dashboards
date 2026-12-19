package plugin

import (
	"encoding/json"
	"net/http"
)

// MCPHTTP serves an empty tool list: the dashboards stub declares no tools yet
// (FTR.NAB.DSH-0001 tech §2).
func (s *Server) MCPHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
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
		result = map[string]any{"tools": []any{}}
	case "tools/call":
		result = map[string]any{
			"content": []map[string]string{{"type": "text", "text": "dashboards tools are not implemented yet"}},
			"isError": true,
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
