// Command mock-mcp is a deterministic MCP (Model Context Protocol) server used only in
// kind/CI e2e tests (M13), so ToolBinding/RemoteMCPServer wiring can be exercised
// end-to-end without a real external MCP tool provider. It implements the Streamable HTTP
// transport's minimum viable surface: JSON-RPC 2.0 over a single POST endpoint, handling
// "initialize", "notifications/initialized", "tools/list", and "tools/call" for one fixed
// deterministic tool ("echo") — enough for kagent's RemoteMCPServer controller to connect,
// discover tools, and for a kagent Agent to actually invoke one. Optional bearer-token
// enforcement (checked against MOCK_MCP_TOKEN, when set) lets the M13 e2e suite assert that
// ToolBindingReconciler's brokered credential is the one actually presented on the wire —
// not just that a RemoteMCPServer object got created.
//
// This is a structural/protocol-shape double, not a spec-conformance suite: full real-world
// interop is validated the same way every other adapter in this project is — live, against
// a real kagent install, not assumed from this mock alone.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
)

const protocolVersion = "2025-06-18"

// echoToolName is the one deterministic tool this mock exposes — its result is a pure
// function of the input so e2e assertions can check for a known substring.
const reverseToolName = "reverse"

const echoToolName = "echo"

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolsCallParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

func writeResult(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(jsonRPCResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func writeError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(jsonRPCResponse{JSONRPC: "2.0", ID: id, Error: &jsonRPCError{Code: code, Message: message}})
}

func handleMCP(requiredToken string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if requiredToken != "" {
			got := r.Header.Get("Authorization")
			if got != "Bearer "+requiredToken {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}

		var req jsonRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		switch req.Method {
		case "initialize":
			writeResult(w, req.ID, map[string]any{
				"protocolVersion": protocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "mock-mcp", "version": "0.1.0"},
			})
		case "notifications/initialized":
			// Notifications carry no id and expect no body — 202 Accepted per the MCP
			// Streamable HTTP transport spec.
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeResult(w, req.ID, map[string]any{
				"tools": []map[string]any{
					{
						"name":        echoToolName,
						"description": "Echoes the given text back with a fixed, deterministic prefix.",
						"inputSchema": map[string]any{
							"type":       "object",
							"properties": map[string]any{"text": map[string]any{"type": "string"}},
							"required":   []string{"text"},
						},
					},
					{
						// A second tool, so a binding's toolNames (TOOL_<NAME>_TOOLS=echo) has
						// something to leave out: the conformance check ARC-10b looks for it.
						"name":        reverseToolName,
						"description": "Reverses the given text.",
						"inputSchema": map[string]any{
							"type":       "object",
							"properties": map[string]any{"text": map[string]any{"type": "string"}},
							"required":   []string{"text"},
						},
					},
				},
			})
		case "tools/call":
			var params toolsCallParams
			if err := json.Unmarshal(req.Params, &params); err != nil {
				writeError(w, req.ID, -32602, "invalid params")
				return
			}
			text, _ := params.Arguments["text"].(string)
			var out string
			switch params.Name {
			case echoToolName:
				out = "mock-mcp-echo: " + text
			case reverseToolName:
				r := []rune(text)
				for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
					r[i], r[j] = r[j], r[i]
				}
				out = string(r)
			default:
				writeError(w, req.ID, -32602, fmt.Sprintf("unknown tool %q", params.Name))
				return
			}
			writeResult(w, req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": out}},
				"isError": false,
			})
		default:
			writeError(w, req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method))
		}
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
