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

package gatewayextproc

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExtractContextID(t *testing.T) {
	tests := []struct {
		name          string
		body          string
		wantID        string
		wantIsMsgSend bool
	}{
		{"with contextId", `{"jsonrpc":"2.0","method":"message/send","params":{"message":{"contextId":"conv-123","parts":[]}}}`, "conv-123", true},
		{"without contextId", `{"jsonrpc":"2.0","method":"message/send","params":{"message":{"parts":[]}}}`, "", true},
		{"different method", `{"jsonrpc":"2.0","method":"tasks/get","params":{}}`, "", false},
		{"malformed JSON", `not json`, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, ok := extractContextID([]byte(tt.body))
			if id != tt.wantID || ok != tt.wantIsMsgSend {
				t.Errorf("extractContextID(%q) = (%q, %v), want (%q, %v)", tt.body, id, ok, tt.wantID, tt.wantIsMsgSend)
			}
		})
	}
}

func TestInjectContextID(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"kind":"message","messageId":"abc"}}`)
	got := injectContextID(body, "conv-456")
	if got == nil {
		t.Fatal("injectContextID returned nil, want a mutated body")
	}
	var envelope map[string]any
	if err := json.Unmarshal(got, &envelope); err != nil {
		t.Fatalf("mutated body isn't valid JSON: %v", err)
	}
	result := envelope["result"].(map[string]any)
	if result["contextId"] != "conv-456" {
		t.Errorf("result.contextId = %v, want conv-456", result["contextId"])
	}
	if result["messageId"] != "abc" {
		t.Error("injectContextID must not drop existing result fields")
	}
}

func TestInjectContextID_NoOpWhenAlreadyPresent(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"contextId":"already-set"}}`)
	if got := injectContextID(body, "conv-456"); got != nil {
		t.Errorf("injectContextID = %s, want nil (no-op) when contextId is already present", got)
	}
}

func TestInjectContextID_NilOnUnparsableBody(t *testing.T) {
	if got := injectContextID([]byte("not json"), "conv-456"); got != nil {
		t.Errorf("injectContextID = %s, want nil for unparsable body", got)
	}
}

func TestInjectContextID_NilWhenNoResultField(t *testing.T) {
	if got := injectContextID([]byte(`{"jsonrpc":"2.0","error":{"code":-1}}`), "conv-456"); got != nil {
		t.Errorf("injectContextID = %s, want nil when there's no result object", got)
	}
}

func TestResponseContextID(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		wantID string
		wantOK bool
	}{
		{"present", `{"jsonrpc":"2.0","result":{"contextId":"conv-1","kind":"message"}}`, "conv-1", true},
		{"absent", `{"jsonrpc":"2.0","result":{"kind":"message"}}`, "", false},
		{"empty string", `{"jsonrpc":"2.0","result":{"contextId":"","kind":"message"}}`, "", false},
		{"no result object", `{"jsonrpc":"2.0","error":{"code":-1}}`, "", false},
		{"malformed JSON", `not json`, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, ok := responseContextID([]byte(tt.body))
			if id != tt.wantID || ok != tt.wantOK {
				t.Errorf("responseContextID(%q) = (%q, %v), want (%q, %v)", tt.body, id, ok, tt.wantID, tt.wantOK)
			}
		})
	}
}

func TestNewContextID_LooksLikeAUUID(t *testing.T) {
	id := newContextID()
	// 5 hyphen-separated hex groups, matching harness-echo's own newID() format.
	if len(id) != 36 {
		t.Errorf("newContextID() = %q, want a 36-character UUID-shaped string", id)
	}
	if id == newContextID() {
		t.Error("two calls to newContextID() produced the same value")
	}
}

func TestExtractContextID_AcceptsMessageStream(t *testing.T) {
	id, ok := extractContextID([]byte(`{"jsonrpc":"2.0","id":1,"method":"message/stream","params":{"message":{"contextId":"ctx-s"}}}`))
	if !ok || id != "ctx-s" {
		t.Errorf("message/stream: ok=%v id=%q, want the same keying as message/send", ok, id)
	}
	if _, ok := extractContextID([]byte(`{"jsonrpc":"2.0","id":1,"method":"tasks/get","params":{}}`)); ok {
		t.Error("tasks/get must not mint a session")
	}
}

func TestInjectRequestContextID(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"message":{"parts":[{"kind":"text","text":"hi"}]}}}`)
	out := injectRequestContextID(body, "minted-1")
	if !strings.Contains(string(out), `"contextId":"minted-1"`) || !strings.Contains(string(out), `"text":"hi"`) {
		t.Errorf("injected = %s", out)
	}
	kept := []byte(`{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"message":{"contextId":"client-1"}}}`)
	if got := injectRequestContextID(kept, "minted-1"); string(got) != string(kept) {
		t.Errorf("a client-supplied contextId must be left alone: %s", got)
	}
	if got := injectRequestContextID([]byte(`{"jsonrpc":"2.0",`), "minted-1"); string(got) != `{"jsonrpc":"2.0",` {
		t.Errorf("unparseable bodies pass through: %s", got)
	}
}

func TestA2AV1Shapes(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"SendStreamingMessage","params":{"message":{"contextId":"c-1","parts":[{"text":"hi"}]}}}`
	if id, ok := extractContextID([]byte(stream)); !ok || id != "c-1" {
		t.Errorf("v1.0 streaming send: %q %v", id, ok)
	}
	if id, ok := responseContextID([]byte(`{"jsonrpc":"2.0","id":1,"result":{"task":{"id":"t","contextId":"up-1"}}}`)); !ok || id != "up-1" {
		t.Errorf("v1.0 task reply: %q %v", id, ok)
	}
	out := injectContextID([]byte(`{"jsonrpc":"2.0","id":1,"result":{"message":{"role":"ROLE_AGENT","parts":[{"text":"x"}]}}}`), "minted")
	if !strings.Contains(string(out), `"message":{"contextId":"minted"`) && !strings.Contains(string(out), `"contextId":"minted","parts"`) {
		t.Errorf("v1.0 message reply: the id goes on the message, not the result: %s", out)
	}
	var env map[string]any
	_ = json.Unmarshal(out, &env)
	if _, onResult := env["result"].(map[string]any)["contextId"]; onResult {
		t.Errorf("contextId set on the v1.0 result wrapper: %s", out)
	}
}

func TestScopedTaskSession(t *testing.T) {
	for body, want := range map[string]string{
		`{"method":"GetTask","params":{"id":"agentidp:s-1:t-9"}}`:           "s-1",
		`{"method":"tasks/resubscribe","params":{"id":"agentidp:s-2:a:b"}}`: "s-2",
		`{"method":"GetTask","params":{"id":"t-9"}}`:                        "",
		`{"method":"GetTask","params":{"id":"agentidp:s-1"}}`:               "",
		`{"method":"SendMessage","params":{"id":"agentidp:s-1:t"}}`:         "",
	} {
		got, ok := scopedTaskSession([]byte(body))
		if got != want || ok != (want != "") {
			t.Errorf("%s → %q %v, want %q", body, got, ok, want)
		}
	}
}
