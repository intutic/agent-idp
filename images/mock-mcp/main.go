// Command mock-mcp is a deterministic MCP (Model Context Protocol) server used only in
// kind/CI e2e tests (M13), so ToolBinding/RemoteMCPServer wiring can be exercised
// end-to-end without a real external MCP tool provider. It implements the Streamable HTTP
// transport at the stateless 2026-07-28 revision (mcpwire.go: server/discover, per-request _meta,
// no session), with tools/list and tools/call for two deterministic tools — enough for kagent's
// RemoteMCPServer controller (go-sdk v1.8.0) and every harness's client to connect, discover tools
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

// handleMCP serves the tools at MCP 2026-07-28 (mcpwire.go). With requiredToken set, every
// request must present it as a bearer.
func handleMCP(requiredToken string) http.HandlerFunc {
	server := mcpServer{name: "mock-mcp", version: "0.3.0", tools: mockTools{}}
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
	mux.HandleFunc("/mcp", handleMCP(requiredToken))

	log.Printf("mock-mcp listening on %s (token-required=%v)", addr, requiredToken != "")
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}
