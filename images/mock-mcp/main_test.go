package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHandleMCP_RequiresTheBearer(t *testing.T) {
	srv := httptest.NewServer(handleMCP("tok"))
	defer srv.Close()
	body := modernCall("tools/list", nil)
	headers := map[string]string{"MCP-Protocol-Version": mcpModernVersion, "Mcp-Method": "tools/list"}
	if status, _, _ := post(t, srv.URL, body, headers); status != http.StatusUnauthorized {
		t.Errorf("without the bearer = %d", status)
	}
	headers["Authorization"] = "Bearer tok"
	if status, reply, _ := post(t, srv.URL, body, headers); status != http.StatusOK || reply["result"] == nil {
		t.Errorf("with the bearer = %d %v", status, reply)
	}
}
