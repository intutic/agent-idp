// Command mock-mcp is a deterministic MCP (Model Context Protocol) server used only in
// kind/CI e2e tests (M13), so ToolBinding/RemoteMCPServer wiring can be exercised
// end-to-end without a real external MCP tool provider. It implements the Streamable HTTP
// transport in both protocol eras (mcpwire.go): the stateless 2026-07-28 revision (server/discover,
// per-request _meta, no session) and the handshake revisions before it (initialize,
// notifications/initialized), with tools/list and tools/call for two deterministic tools — enough
// for kagent's RemoteMCPServer controller (go-sdk v1.8.0 on kagent 1.0, which speaks the stateless
// revision; v1.6.1 on 0.10, the handshake) and every harness's client to connect, discover tools
// and call one. Optional bearer-token
// enforcement (checked against MOCK_MCP_TOKEN, when set) lets the M13 e2e suite assert that
// ToolBindingReconciler's brokered credential is the one actually presented on the wire —
// not just that a RemoteMCPServer object got created.
//
// This is a structural/protocol-shape double, not a spec-conformance suite: full real-world
// interop is validated the same way every other adapter in this project is — live, against
// a real kagent install, not assumed from this mock alone.
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
)

// echoToolName and reverseToolName are this mock's two deterministic tools: their results are a
// pure function of the input, so e2e assertions can check for a known substring. The second one
// gives a binding's toolNames (TOOL_<NAME>_TOOLS=echo) something to leave out: the conformance
// check ARC-10b looks for it.
const (
	echoToolName    = "echo"
	reverseToolName = "reverse"
)

type mockTools struct{}

func (mockTools) list() []map[string]any {
	text := map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}, "required": []string{"text"}}
	return []map[string]any{
		{"name": echoToolName, "description": "Echoes the given text back with a fixed, deterministic prefix.", "inputSchema": text},
		{"name": reverseToolName, "description": "Reverses the given text.", "inputSchema": text},
	}
}

func (mockTools) call(_ context.Context, _ *http.Request, name string, args map[string]any) (string, bool, *jsonRPCError) {
	text, _ := args["text"].(string)
	switch name {
	case echoToolName:
		return "mock-mcp-echo: " + text, false, nil
	case reverseToolName:
		r := []rune(text)
		for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
			r[i], r[j] = r[j], r[i]
		}
		return string(r), false, nil
	}
	return "", false, &jsonRPCError{Code: -32602, Message: fmt.Sprintf("unknown tool %q", name)}
}

// handleMCP serves the tools in both MCP eras (mcpwire.go), or with modernOnly in 2026-07-28 only
// (MOCK_MCP_STATELESS_ONLY=1: the conformance check ARC-10c). With requiredToken set, every
// request must present it as a bearer.
func handleMCP(requiredToken string, modernOnly bool) http.HandlerFunc {
	server := mcpServer{name: "mock-mcp", version: "0.2.0", tools: mockTools{}, modernOnly: modernOnly}
	return func(w http.ResponseWriter, r *http.Request) {
		if requiredToken != "" && r.Header.Get("Authorization") != "Bearer "+requiredToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		server.ServeHTTP(w, r)
	}
}

func main() {
	addr := ":8080"
	requiredToken := os.Getenv("MOCK_MCP_TOKEN")

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/mcp", handleMCP(requiredToken, os.Getenv("MOCK_MCP_STATELESS_ONLY") == "1"))

	log.Printf("mock-mcp listening on %s (token-required=%v, stateless-only=%v)", addr, requiredToken != "", os.Getenv("MOCK_MCP_STATELESS_ONLY") == "1")
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}
