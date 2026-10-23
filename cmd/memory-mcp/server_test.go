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
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeMemoryOps is an in-memory memoryOps double — this file's own tests exercise the
// HTTP/JSON-RPC layer only, never a real Postgres connection (that's store_test.go's job,
// scoped to the pieces that don't need one: applyDLP and identifierPattern).
type fakeMemoryOps struct {
	data      map[string]string // "namespace/binding/id" -> text
	writeErr  error
	searchHit []searchResult
}

func newFakeMemoryOps() *fakeMemoryOps { return &fakeMemoryOps{data: map[string]string{}} }

func key(namespace, binding, id string) string { return namespace + "/" + binding + "/" + id }

func (f *fakeMemoryOps) write(_ context.Context, namespace, binding, id, text string) (string, error) {
	if f.writeErr != nil {
		return "", f.writeErr
	}
	f.data[key(namespace, binding, id)] = text
	return text, nil
}

func (f *fakeMemoryOps) read(_ context.Context, namespace, binding, id string) (string, bool, error) {
	text, ok := f.data[key(namespace, binding, id)]
	return text, ok, nil
}

func (f *fakeMemoryOps) search(_ context.Context, _, _, _ string, _ int) ([]searchResult, error) {
	return f.searchHit, nil
}

// namespace and binding are fixed: every caller passes the same pair, and path-scoping
// itself is covered by TestServeMCP_PathScoping rather than by varying them here.
func callMCP(t *testing.T, store memoryOps, method string, params any) map[string]any {
	t.Helper()
	// A 2026-07-28 request: params carry the _meta version, mirrored with the method (and a
	// tool's name) into headers.
	raw, _ := json.Marshal(params)
	fields := map[string]any{}
	_ = json.Unmarshal(raw, &fields)
	if fields == nil {
		fields = map[string]any{}
	}
	fields["_meta"] = map[string]any{mcpMetaVersion: mcpModernVersion}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "1", "method": method, "params": fields})
	const namespace, binding = "ns", "b"
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/mcp/%s/%s", namespace, binding), strings.NewReader(string(body)))
	req.Header.Set("MCP-Protocol-Version", mcpModernVersion)
	req.Header.Set("Mcp-Method", method)
	if name, ok := fields["name"].(string); ok {
		req.Header.Set("Mcp-Name", name)
	}
	req.SetPathValue("namespace", namespace)
	req.SetPathValue("binding", binding)
	rec := httptest.NewRecorder()
	handleMCP(store)(rec, req)

	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v (body=%s)", err, rec.Body.String())
	}
	return resp
}

func TestHandleMCP_ToolsList(t *testing.T) {
	resp := callMCP(t, newFakeMemoryOps(), "tools/list", nil)
	result := resp["result"].(map[string]any)
	tools := result["tools"].([]any)
	if len(tools) != 3 {
		t.Fatalf("len(tools) = %d, want 3", len(tools))
	}
	names := map[string]bool{}
	for _, tool := range tools {
		names[tool.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{toolWrite, toolRead, toolSearch} {
		if !names[want] {
			t.Errorf("tools/list missing %q", want)
		}
	}
}

func TestHandleToolsCall_Write(t *testing.T) {
	store := newFakeMemoryOps()
	resp := callMCP(t, store, "tools/call", toolsCallParams{
		Name: toolWrite, Arguments: map[string]any{"id": "note-1", "text": "hello"},
	})
	result := resp["result"].(map[string]any)
	if result["isError"] != false {
		t.Errorf("isError = %v, want false", result["isError"])
	}
	if got, ok, _ := store.read(context.Background(), "ns", "b", "note-1"); !ok || got != "hello" {
		t.Errorf("store.read after write = (%q, %v), want (\"hello\", true)", got, ok)
	}
}

func TestHandleToolsCall_Write_MissingArgsIsError(t *testing.T) {
	resp := callMCP(t, newFakeMemoryOps(), "tools/call", toolsCallParams{
		Name: toolWrite, Arguments: map[string]any{"id": "note-1"},
	})
	result := resp["result"].(map[string]any)
	if result["isError"] != true {
		t.Errorf("isError = %v, want true (text is missing)", result["isError"])
	}
}

func TestHandleToolsCall_Write_PropagatesStoreErrorAsIsError(t *testing.T) {
	store := newFakeMemoryOps()
	store.writeErr = fmt.Errorf("write blocked by DLP policy %q", "no-secrets")
	resp := callMCP(t, store, "tools/call", toolsCallParams{
		Name: toolWrite, Arguments: map[string]any{"id": "note-1", "text": "AKIAIOSFODNN7EXAMPLE"},
	})
	result := resp["result"].(map[string]any)
	if result["isError"] != true {
		t.Errorf("isError = %v, want true", result["isError"])
	}
	content := result["content"].([]any)[0].(map[string]any)
	if !strings.Contains(content["text"].(string), "blocked by DLP policy") {
		t.Errorf("content text = %q, want it to mention the DLP block", content["text"])
	}
}

func TestHandleToolsCall_Read_NotFoundIsNotAnError(t *testing.T) {
	resp := callMCP(t, newFakeMemoryOps(), "tools/call", toolsCallParams{
		Name: toolRead, Arguments: map[string]any{"id": "missing"},
	})
	result := resp["result"].(map[string]any)
	if result["isError"] != false {
		t.Errorf("isError = %v, want false — a missing id is a normal empty result, not a failure", result["isError"])
	}
}

func TestHandleToolsCall_Search_FormatsEachHit(t *testing.T) {
	store := newFakeMemoryOps()
	store.searchHit = []searchResult{{ID: "a", Text: "first"}, {ID: "b", Text: "second"}}
	resp := callMCP(t, store, "tools/call", toolsCallParams{
		Name: toolSearch, Arguments: map[string]any{"query": "anything"},
	})
	result := resp["result"].(map[string]any)
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "first") || !strings.Contains(text, "second") {
		t.Errorf("search result text = %q, want both hits present", text)
	}
}

func TestHandleToolsCall_UnknownTool(t *testing.T) {
	resp := callMCP(t, newFakeMemoryOps(), "tools/call", toolsCallParams{Name: "does_not_exist"})
	if resp["error"] == nil {
		t.Fatal("expected a JSON-RPC error for an unknown tool")
	}
}
