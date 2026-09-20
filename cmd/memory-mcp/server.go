/*
Copyright 2026 Agent-IDP Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// memoryOps is the subset of *memoryStore this file depends on — narrowed to an interface
// so the HTTP/JSON-RPC layer's own tests can inject a fake instead of a real Postgres
// connection, matching this codebase's established "narrow to an interface, fake the
// external dependency" convention (e.g. internal/controller.UsageStore).
type memoryOps interface {
	write(ctx context.Context, namespace, binding, id, text string) (string, error)
	read(ctx context.Context, namespace, binding, id string) (string, bool, error)
	search(ctx context.Context, namespace, binding, query string, limit int) ([]searchResult, error)
}

var _ memoryOps = (*memoryStore)(nil)

// The JSON-RPC/Streamable-HTTP wire shapes below duplicate images/mock-mcp/main.go's own
// types verbatim (not shared: that image is a separate Go module with no dependency on this
// one, and vice versa) — this binary is this codebase's SECOND MCP server implementation,
// following the exact same minimum-viable-surface convention that one's own doc describes:
// "initialize", "notifications/initialized", "tools/list", "tools/call" only.
const protocolVersion = "2025-06-18"

const (
	toolWrite  = "memory_write"
	toolRead   = "memory_read"
	toolSearch = "memory_search"
)

const defaultSearchLimit = 10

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

func writeRPCError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(jsonRPCResponse{JSONRPC: "2.0", ID: id, Error: &jsonRPCError{Code: code, Message: message}})
}

// toolResult renders one tools/call MCP response — a single text content block, isError
// set when text itself represents a failure (a DLP block, a resolve failure) rather than a
// genuine result. Every failure this binary can hit is reported this way (never a
// transport-level 5xx) so the calling agent's own LLM sees the failure as ordinary tool
// output, matching how images/mock-mcp/main.go's own tools/call handler never fails the
// JSON-RPC envelope itself over a tool-level problem.
func toolResult(w http.ResponseWriter, id json.RawMessage, text string, isError bool) {
	writeResult(w, id, map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": isError,
	})
}

func handleMCP(store memoryOps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		namespace := r.PathValue("namespace")
		binding := r.PathValue("binding")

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
				"serverInfo":      map[string]any{"name": "memory-mcp", "version": "0.1.0"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeResult(w, req.ID, map[string]any{"tools": toolDefinitions()})
		case "tools/call":
			handleToolsCall(w, r.Context(), store, namespace, binding, req)
		default:
			writeRPCError(w, req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method))
		}
	}
}

func toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name": toolWrite,
			"description": "Stores a piece of text in this agent's own memory under the given id, overwriting any " +
				"existing value for that id. Subject to this binding's own DLP policy, if configured.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":   map[string]any{"type": "string"},
					"text": map[string]any{"type": "string"},
				},
				"required": []string{"id", "text"},
			},
		},
		{
			"name":        toolRead,
			"description": "Reads back the text previously stored under the given id, if any.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"id": map[string]any{"type": "string"}},
				"required":   []string{"id"},
			},
		},
		{
			"name":        toolSearch,
			"description": "Finds previously stored memories whose text contains the given query (case-insensitive substring match), most recent first.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string"},
					"limit": map[string]any{"type": "integer"},
				},
				"required": []string{"query"},
			},
		},
	}
}

func handleToolsCall(w http.ResponseWriter, ctx context.Context, store memoryOps, namespace, binding string, req jsonRPCRequest) {
	var params toolsCallParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		writeRPCError(w, req.ID, -32602, "invalid params")
		return
	}

	switch params.Name {
	case toolWrite:
		id, _ := params.Arguments["id"].(string)
		text, _ := params.Arguments["text"].(string)
		if id == "" || text == "" {
			toolResult(w, req.ID, "memory_write requires both id and text", true)
			return
		}
		stored, err := store.write(ctx, namespace, binding, id, text)
		if err != nil {
			toolResult(w, req.ID, err.Error(), true)
			return
		}
		if stored != text {
			toolResult(w, req.ID, fmt.Sprintf("stored id %q (redacted by DLP policy before persisting)", id), false)
			return
		}
		toolResult(w, req.ID, fmt.Sprintf("stored id %q", id), false)

	case toolRead:
		id, _ := params.Arguments["id"].(string)
		if id == "" {
			toolResult(w, req.ID, "memory_read requires id", true)
			return
		}
		text, found, err := store.read(ctx, namespace, binding, id)
		if err != nil {
			toolResult(w, req.ID, err.Error(), true)
			return
		}
		if !found {
			toolResult(w, req.ID, fmt.Sprintf("no memory found for id %q", id), false)
			return
		}
		toolResult(w, req.ID, text, false)

	case toolSearch:
		query, _ := params.Arguments["query"].(string)
		if query == "" {
			toolResult(w, req.ID, "memory_search requires query", true)
			return
		}
		limit := defaultSearchLimit
		if l, ok := params.Arguments["limit"].(float64); ok && l > 0 {
			limit = int(l)
		}
		results, err := store.search(ctx, namespace, binding, query, limit)
		if err != nil {
			toolResult(w, req.ID, err.Error(), true)
			return
		}
		if len(results) == 0 {
			toolResult(w, req.ID, "no matching memories found", false)
			return
		}
		var text strings.Builder
		for _, r := range results {
			fmt.Fprintf(&text, "%s: %s\n", r.ID, r.Text)
		}
		toolResult(w, req.ID, text.String(), false)

	default:
		writeRPCError(w, req.ID, -32602, fmt.Sprintf("unknown tool %q", params.Name))
	}
}
