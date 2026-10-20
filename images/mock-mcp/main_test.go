package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHandleMCP_RequiresTheBearerInBothEras(t *testing.T) {
	srv := httptest.NewServer(handleMCP("tok", false))
	defer srv.Close()
	legacy := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}
	modern := modernCall("tools/list", nil)
	modernHeaders := map[string]string{"MCP-Protocol-Version": mcpModernVersion, "Mcp-Method": "tools/list"}
	for name, tc := range map[string]struct {
		body    map[string]any
		headers map[string]string
	}{"legacy": {legacy, map[string]string{}}, "modern": {modern, modernHeaders}} {
		if status, _, _ := post(t, srv.URL, tc.body, tc.headers); status != http.StatusUnauthorized {
			t.Errorf("%s without the bearer = %d", name, status)
		}
		tc.headers["Authorization"] = "Bearer tok"
		if status, body, _ := post(t, srv.URL, tc.body, tc.headers); status != http.StatusOK || body["result"] == nil {
			t.Errorf("%s with the bearer = %d %v", name, status, body)
		}
	}
}
