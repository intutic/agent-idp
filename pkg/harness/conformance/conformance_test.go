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

package conformance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeAgent serves the contract; the flags break one rule each.
type fakeAgent struct {
	noCardURL, taskResult, badUnknownCode, v1Card bool
	cardURL                                       string
}

func (f *fakeAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/.well-known/agent-card.json") {
		card := map[string]any{"name": "fake", "description": "d", "version": "1", "skills": []any{},
			"protocolVersion": "0.3.0", "defaultInputModes": []any{"text/plain"}, "defaultOutputModes": []any{"text/plain"}}
		switch {
		case f.v1Card:
			delete(card, "protocolVersion")
			card["supportedInterfaces"] = []any{map[string]any{"url": f.cardURL, "protocolBinding": "JSONRPC", "protocolVersion": "1.0"}}
		case !f.noCardURL:
			card["url"] = f.cardURL
		}
		_ = json.NewEncoder(w).Encode(card)
		return
	}
	var req struct {
		ID     any    `json:"id"`
		Method string `json:"method"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "parse error"}})
		return
	}
	if req.Method == "message/stream" {
		// ARC-9: the smallest conformant stream — a submitted Task, the reply as an artifact,
		// a final completed status — as JSON-RPC responses over SSE.
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range []map[string]any{
			{"kind": "task", "id": "t", "status": map[string]any{"state": "submitted"}},
			{"kind": "artifact-update", "taskId": "t", "artifact": map[string]any{"parts": []any{map[string]any{"kind": "text", "text": "hello"}}}},
			{"kind": "status-update", "taskId": "t", "final": true, "status": map[string]any{"state": "completed"}},
		} {
			frame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": ev})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
		}
		return
	}
	if req.Method != "message/send" {
		code := -32601
		if f.badUnknownCode {
			code = -32000
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": code, "message": "nope"}})
		return
	}
	agentText := []any{map[string]any{"kind": "text", "text": "hello"}}
	result := map[string]any{"kind": "message", "role": "agent", "messageId": "m", "parts": agentText}
	if f.taskResult {
		result = map[string]any{"kind": "task", "id": "t", "artifacts": []any{map[string]any{"parts": agentText}}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}

func run(t *testing.T, f *fakeAgent, expectedURL string) Report {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	if f.cardURL == "" {
		f.cardURL = srv.URL + "/"
	}
	return Run(context.Background(), srv.Client(), srv.URL, Options{ExpectedURL: expectedURL})
}

func failed(rep Report) []string {
	var ids []string
	for _, r := range rep.Results {
		if !r.Passed {
			ids = append(ids, r.ID)
		}
	}
	return ids
}

func TestRun(t *testing.T) {
	if rep := run(t, &fakeAgent{}, ""); !rep.Conformant() || len(failed(rep)) != 0 {
		t.Errorf("compliant agent: %s", rep)
	}
	if rep := run(t, &fakeAgent{taskResult: true}, ""); len(failed(rep)) != 0 {
		t.Errorf("task-shaped result must be accepted: %s", rep)
	}

	rep := run(t, &fakeAgent{noCardURL: true}, "")
	if rep.Conformant() || strings.Join(failed(rep), ",") != "ARC-3" {
		t.Errorf("card without url: failed=%v", failed(rep))
	}

	rep = run(t, &fakeAgent{cardURL: "http://elsewhere/"}, "http://gateway/a2a/ns/agent/")
	if strings.Join(failed(rep), ",") != "ARC-3" {
		t.Errorf("card url mismatch: failed=%v", failed(rep))
	}

	rep = run(t, &fakeAgent{v1Card: true}, "")
	if len(failed(rep)) != 0 {
		t.Errorf("an A2A v1.0 card (supportedInterfaces) must be accepted: failed=%v", failed(rep))
	}

	rep = run(t, &fakeAgent{badUnknownCode: true}, "")
	if !rep.Conformant() || strings.Join(failed(rep), ",") != "ARC-7" {
		t.Errorf("a SHOULD failure must not break conformance: conformant=%v failed=%v", rep.Conformant(), failed(rep))
	}
	if !strings.Contains(rep.String(), "FAIL ARC-7") || !strings.Contains(rep.String(), "=> CONFORMANT") {
		t.Errorf("report rendering:\n%s", rep)
	}
}

func TestRun_Unreachable(t *testing.T) {
	rep := Run(context.Background(), http.DefaultClient, "http://127.0.0.1:1/", Options{})
	if rep.Conformant() {
		t.Error("an unreachable endpoint cannot be conformant")
	}
}
