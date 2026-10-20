// Tests of mcpwire.go, kept byte-identical in cmd/memory-mcp and images/mock-mcp with it
// (hack/check-mcp-wire-sync.sh). The official Go SDK's client (modelcontextprotocol/go-sdk) is
// the counterpart: it speaks 2026-07-28 by default and the handshake when asked to.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// wireTools is one tool, "shout", for the envelope's own tests.
type wireTools struct{}

func (wireTools) list() []map[string]any {
	return []map[string]any{{"name": "shout", "description": "Upper-cases text.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}, "required": []string{"text"}}}}
}

func (wireTools) call(_ context.Context, _ *http.Request, name string, args map[string]any) (string, bool, *jsonRPCError) {
	if name != "shout" {
		return "", false, &jsonRPCError{Code: -32602, Message: "unknown tool " + name}
	}
	text, _ := args["text"].(string)
	return strings.ToUpper(text), false, nil
}

func wireServer() *httptest.Server {
	return httptest.NewServer(mcpServer{name: "wire-test", version: "1", tools: wireTools{}})
}

func TestMCPWire_OfficialClientBothEras(t *testing.T) {
	srv := wireServer()
	defer srv.Close()
	for _, version := range []string{"", "2025-11-25", "2025-06-18"} {
		client := mcp.NewClient(&mcp.Implementation{Name: "go-sdk", Version: "test"}, nil)
		session, err := client.Connect(context.Background(),
			&mcp.StreamableClientTransport{Endpoint: srv.URL, DisableStandaloneSSE: true, MaxRetries: -1},
			&mcp.ClientSessionOptions{ProtocolVersion: version})
		if err != nil {
			t.Fatalf("version %q: connect: %v", version, err)
		}
		tools, err := session.ListTools(context.Background(), nil)
		if err != nil || len(tools.Tools) != 1 || tools.Tools[0].Name != "shout" {
			t.Fatalf("version %q: tools = %+v, %v", version, tools, err)
		}
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "shout", Arguments: map[string]any{"text": "hi"}})
		if err != nil {
			t.Fatalf("version %q: call: %v", version, err)
		}
		if got := res.Content[0].(*mcp.TextContent).Text; got != "HI" || res.IsError {
			t.Errorf("version %q: result = %q (isError %v)", version, got, res.IsError)
		}
		_ = session.Close()
	}
}

// post sends one raw JSON-RPC request with headers and returns the status, the decoded body and
// the response headers.
func post(t *testing.T, url string, body map[string]any, headers map[string]string) (int, map[string]any, http.Header) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out, resp.Header
}

func modernCall(method string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = map[string]any{mcpMetaVersion: mcpModernVersion, "io.modelcontextprotocol/clientInfo": map[string]any{"name": "t", "version": "1"},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{}}
	return map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
}

func errorCode(body map[string]any) float64 {
	e, _ := body["error"].(map[string]any)
	c, _ := e["code"].(float64)
	return c
}

func TestMCPWire_ModernRules(t *testing.T) {
	srv := wireServer()
	defer srv.Close()
	headers := func(method, name string) map[string]string {
		h := map[string]string{"MCP-Protocol-Version": mcpModernVersion, "Mcp-Method": method}
		if name != "" {
			h["Mcp-Name"] = name
		}
		return h
	}

	call := modernCall("tools/call", map[string]any{"name": "shout", "arguments": map[string]any{"text": "x"}})
	status, body, respHeaders := post(t, srv.URL, call, headers("tools/call", "shout"))
	result, _ := body["result"].(map[string]any)
	if status != 200 || result["resultType"] != "complete" {
		t.Errorf("tools/call = %d %v", status, body)
	}
	if respHeaders.Get("Mcp-Session-Id") != "" {
		t.Error("a modern request must never mint a session")
	}

	status, body, _ = post(t, srv.URL, modernCall("server/discover", nil), headers("server/discover", ""))
	result, _ = body["result"].(map[string]any)
	if status != 200 || result["resultType"] != "complete" || !strings.Contains(strings.Join(toStrings(result["supportedVersions"]), ","), mcpModernVersion) {
		t.Errorf("server/discover = %d %v", status, body)
	}

	// Discover and list results MUST carry caching hints: a strict client (Claude Code's) rejects
	// a tools/list without them, and so drops every tool.
	for _, method := range []string{"server/discover", "tools/list"} {
		_, body, _ := post(t, srv.URL, modernCall(method, nil), headers(method, ""))
		result, _ := body["result"].(map[string]any)
		ttl, isNumber := result["ttlMs"].(float64)
		if !isNumber || ttl < 0 || (result["cacheScope"] != "public" && result["cacheScope"] != "private") {
			t.Errorf("%s carries ttlMs %v and cacheScope %v, want a number >= 0 and public or private", method, result["ttlMs"], result["cacheScope"])
		}
	}

	// The base64 sentinel form of Mcp-Name is decoded before comparison.
	status, _, _ = post(t, srv.URL, modernCall("tools/call", map[string]any{"name": "shout", "arguments": map[string]any{"text": "x"}}),
		headers("tools/call", "=?base64?c2hvdXQ=?="))
	if status != 200 {
		t.Errorf("a base64-encoded Mcp-Name = %d", status)
	}

	for name, tc := range map[string]struct {
		body    map[string]any
		headers map[string]string
		status  int
		code    float64
	}{
		"missing Mcp-Method":    {modernCall("tools/list", nil), map[string]string{"MCP-Protocol-Version": mcpModernVersion}, 400, errHeaderMismatch},
		"mismatched Mcp-Name":   {modernCall("tools/call", map[string]any{"name": "shout"}), headers("tools/call", "whisper"), 400, errHeaderMismatch},
		"header without _meta":  {map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, headers("tools/list", ""), 400, errHeaderMismatch},
		"unknown modern method": {modernCall("resources/list", nil), headers("resources/list", ""), 404, -32601},
	} {
		status, body, _ := post(t, srv.URL, tc.body, tc.headers)
		if status != tc.status || errorCode(body) != tc.code {
			t.Errorf("%s = %d %v, want %d %v", name, status, body, tc.status, tc.code)
		}
	}

	future := modernCall("tools/list", nil)
	future["params"].(map[string]any)["_meta"].(map[string]any)[mcpMetaVersion] = "2099-01-01"
	status, body, _ = post(t, srv.URL, future, map[string]string{"MCP-Protocol-Version": "2099-01-01", "Mcp-Method": "tools/list"})
	data, _ := body["error"].(map[string]any)["data"].(map[string]any)
	if status != 400 || errorCode(body) != errUnsupportedVersion || data["requested"] != "2099-01-01" || len(toStrings(data["supported"])) == 0 {
		t.Errorf("an unsupported version = %d %v", status, body)
	}
}

func TestMCPWire_LegacyInitialize(t *testing.T) {
	srv := wireServer()
	defer srv.Close()
	for requested, want := range map[string]string{"2025-06-18": "2025-06-18", "2024-11-05": mcpLatestLegacyVersion, "": mcpLatestLegacyVersion} {
		_, body, _ := post(t, srv.URL, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize",
			"params": map[string]any{"protocolVersion": requested, "capabilities": map[string]any{}}}, nil)
		result, _ := body["result"].(map[string]any)
		if result["protocolVersion"] != want {
			t.Errorf("initialize(%q) negotiated %v, want %s", requested, result["protocolVersion"], want)
		}
	}
}

func toStrings(v any) []string {
	items, _ := v.([]any)
	out := make([]string, 0, len(items))
	for _, i := range items {
		if s, ok := i.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestMCPWire_ModernOnly(t *testing.T) {
	srv := httptest.NewServer(mcpServer{name: "wire-test", version: "1", tools: wireTools{}, modernOnly: true})
	defer srv.Close()
	status, body, _ := post(t, srv.URL, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}}}, nil)
	if status != 400 || errorCode(body) != errUnsupportedVersion {
		t.Errorf("initialize on a modern-only server = %d %v, want 400 naming the versions served", status, body)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "go-sdk", Version: "test"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: srv.URL, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatalf("a modern client: %v", err)
	}
	defer func() { _ = session.Close() }()
	if _, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "shout", Arguments: map[string]any{"text": "x"}}); err != nil {
		t.Errorf("a modern client's call: %v", err)
	}
}
