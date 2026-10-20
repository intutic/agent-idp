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

// The MCP envelope (both protocol eras) is mcpwire.go, kept identical to images/mock-mcp's.

const (
	toolWrite  = "memory_write"
	toolRead   = "memory_read"
	toolSearch = "memory_search"
)

const defaultSearchLimit = 10

type toolsCallParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

// memoryTools offers a binding's memory as three tools. Every failure is reported as tool
// output with isError (never a transport-level 5xx), so the calling agent's own model sees it.
type memoryTools struct{ store memoryOps }

func (memoryTools) list() []map[string]any { return toolDefinitions() }

// handleMCP serves one binding's tools: /mcp/{namespace}/{binding}.
func handleMCP(store memoryOps) http.HandlerFunc {
	return mcpServer{name: "memory-mcp", version: "0.2.0", tools: memoryTools{store: store}}.ServeHTTP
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

func (t memoryTools) call(ctx context.Context, r *http.Request, name string, args map[string]any) (string, bool, *jsonRPCError) {
	namespace, binding, store := r.PathValue("namespace"), r.PathValue("binding"), t.store
	switch name {
	case toolWrite:
		id, _ := args["id"].(string)
		text, _ := args["text"].(string)
		if id == "" || text == "" {
			return "memory_write requires both id and text", true, nil
		}
		stored, err := store.write(ctx, namespace, binding, id, text)
		if err != nil {
			return err.Error(), true, nil
		}
		if stored != text {
			return fmt.Sprintf("stored id %q (redacted by DLP policy before persisting)", id), false, nil
		}
		return fmt.Sprintf("stored id %q", id), false, nil

	case toolRead:
		id, _ := args["id"].(string)
		if id == "" {
			return "memory_read requires id", true, nil
		}
		text, found, err := store.read(ctx, namespace, binding, id)
		if err != nil {
			return err.Error(), true, nil
		}
		if !found {
			return fmt.Sprintf("no memory found for id %q", id), false, nil
		}
		return text, false, nil

	case toolSearch:
		query, _ := args["query"].(string)
		if query == "" {
			return "memory_search requires query", true, nil
		}
		limit := defaultSearchLimit
		if l, ok := args["limit"].(float64); ok && l > 0 {
			limit = int(l)
		}
		results, err := store.search(ctx, namespace, binding, query, limit)
		if err != nil {
			return err.Error(), true, nil
		}
		if len(results) == 0 {
			return "no matching memories found", false, nil
		}
		var text strings.Builder
		for _, r := range results {
			fmt.Fprintf(&text, "%s: %s\n", r.ID, r.Text)
		}
		return text.String(), false, nil

	default:
		return "", false, &jsonRPCError{Code: -32602, Message: fmt.Sprintf("unknown tool %q", name)}
	}
}
