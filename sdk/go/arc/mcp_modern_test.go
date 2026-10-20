package arc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestMCPClientSpeaksTheStatelessRevisionFirst drives the client against a 2026-07-28-only
// server: every request carries its version in _meta and the mirrored headers, no handshake and
// no session.
func TestMCPClientSpeaksTheStatelessRevisionFirst(t *testing.T) {
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		methods = append(methods, req.Method)
		meta, _ := req.Params["_meta"].(map[string]any)
		if meta["io.modelcontextprotocol/protocolVersion"] != MCPProtocolVersion || r.Header.Get("Mcp-Protocol-Version") != MCPProtocolVersion ||
			r.Header.Get("Mcp-Method") != req.Method || r.Header.Get("Mcp-Session-Id") != "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32020, "message": "Header mismatch"}})
			return
		}
		var result map[string]any
		switch req.Method {
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "echo ✓", "inputSchema": map[string]any{"type": "object"}}}}
		case "tools/call":
			if r.Header.Get("Mcp-Name") != mcpHeaderValue("echo ✓") {
				t.Errorf("Mcp-Name = %q: a non-ASCII name travels base64-encoded", r.Header.Get("Mcp-Name"))
			}
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}}
		}
		result["resultType"] = "complete"
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()

	c := &mcpClient{binding: Tool{Name: "t", URL: srv.URL}}
	tools, err := c.tools(context.Background())
	if err != nil || len(tools) != 1 {
		t.Fatalf("tools = %v, %v", tools, err)
	}
	if out, err := tools[0].Call(context.Background(), map[string]any{}); err != nil || out != "ok" {
		t.Fatalf("call = %q, %v", out, err)
	}
	if c.legacy || len(methods) != 2 || methods[0] != "tools/list" || methods[1] != "tools/call" {
		t.Errorf("methods = %v (legacy %v): a modern server is never asked to initialize", methods, c.legacy)
	}
	if got := mcpHeaderValue("plain"); got != "plain" {
		t.Errorf("mcpHeaderValue(plain) = %q", got)
	}
}
