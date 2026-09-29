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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestA2AClient_Run_DirectMessageReply(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonrpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method != "message/send" {
			t.Errorf("method = %q, want message/send", req.Method)
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"kind":"message","messageId":"m1","role":"agent","parts":[{"kind":"text","text":"hello back"}]}}`))
	}))
	defer srv.Close()

	c := &a2aClient{baseURL: srv.URL, httpClient: srv.Client()}
	got, err := c.run(context.Background(), "ctx-1", "hi")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got != "hello back" {
		t.Errorf("run() = %q, want %q", got, "hello back")
	}
}

func TestA2AClient_Run_TaskAlreadyTerminal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"kind":"task","id":"task-1","status":{"state":"completed"},` +
			`"artifacts":[{"parts":[{"kind":"text","text":"final answer"}]}]}}`))
	}))
	defer srv.Close()

	c := &a2aClient{baseURL: srv.URL, httpClient: srv.Client()}
	got, err := c.run(context.Background(), "ctx-1", "hi")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got != "final answer" {
		t.Errorf("run() = %q, want %q", got, "final answer")
	}
}

func TestA2AClient_Run_PollsUntilTerminal(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonrpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		n := calls.Add(1)
		switch {
		case req.Method == "message/send":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"kind":"task","id":"task-1","status":{"state":"working"}}}`))
		case req.Method == "tasks/get" && n < 3:
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"kind":"task","id":"task-1","status":{"state":"working"}}}`))
		default:
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"kind":"task","id":"task-1","status":{"state":"completed"},` +
				`"artifacts":[{"parts":[{"kind":"text","text":"done after polling"}]}]}}`))
		}
	}))
	defer srv.Close()

	c := &a2aClient{baseURL: srv.URL, httpClient: srv.Client(), pollInterval: 5 * time.Millisecond}
	got, err := c.run(context.Background(), "ctx-1", "hi")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got != "done after polling" {
		t.Errorf("run() = %q, want %q", got, "done after polling")
	}
	if calls.Load() < 3 {
		t.Errorf("expected at least 3 calls (1 send + >=2 polls), got %d", calls.Load())
	}
}

func TestA2AClient_Run_FailedTaskStillReturnsWhateverTextExists(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"kind":"task","id":"task-1","status":{"state":"failed"},` +
			`"parts":[{"kind":"text","text":"error details"}]}}`))
	}))
	defer srv.Close()

	c := &a2aClient{baseURL: srv.URL, httpClient: srv.Client()}
	// A failed task is still a TERMINAL state — run() returns normally (no error) with
	// whatever text the failure carried; it is the CALLER's job (main's exit code /
	// AgentWorkflowReconciler reading the step's own reported phase) to decide that
	// "failed" means the step itself failed, not this client's.
	got, err := c.run(context.Background(), "ctx-1", "hi")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got != "error details" {
		t.Errorf("run() = %q, want %q", got, "error details")
	}
}

func TestA2AClient_Run_JSONRPCErrorFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","error":{"code":-32601,"message":"method not found"}}`))
	}))
	defer srv.Close()

	c := &a2aClient{baseURL: srv.URL, httpClient: srv.Client()}
	_, err := c.run(context.Background(), "ctx-1", "hi")
	if err == nil {
		t.Fatal("run() with a JSON-RPC error response = nil error, want an error")
	}
	if !strings.Contains(err.Error(), "method not found") {
		t.Errorf("error = %v, want it to mention the JSON-RPC error message", err)
	}
}

func TestA2AClient_Run_ContextIDReusedAsMessageID(t *testing.T) {
	var gotParams messageSendParams
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params messageSendParams `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotParams = req.Params
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"kind":"message","parts":[{"kind":"text","text":"ok"}]}}`))
	}))
	defer srv.Close()

	c := &a2aClient{baseURL: srv.URL, httpClient: srv.Client()}
	if _, err := c.run(context.Background(), "awf-uid-step1", "hi"); err != nil {
		t.Fatalf("run: %v", err)
	}
	if gotParams.Message.ContextID != "awf-uid-step1" {
		t.Errorf("contextId = %q, want awf-uid-step1", gotParams.Message.ContextID)
	}
	if gotParams.Message.MessageID != "awf-uid-step1" {
		t.Errorf("messageId = %q, want the SAME deterministic value as contextId (this binary's own idempotency contract)", gotParams.Message.MessageID)
	}
}

func TestA2AClient_Run_DeadlineExceededWhileTaskNeverResolves(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"kind":"task","id":"task-1","status":{"state":"working"}}}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	c := &a2aClient{baseURL: srv.URL, httpClient: srv.Client(), pollInterval: 5 * time.Millisecond}
	_, err := c.run(ctx, "ctx-1", "hi")
	if err == nil {
		t.Fatal("run() against a task that never resolves = nil error, want a deadline error")
	}
}

func TestA2AClient_PresentsTheGatewayToken(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"kind":"message","messageId":"m1","role":"agent","parts":[{"kind":"text","text":"ok"}]}}`))
	}))
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &a2aClient{baseURL: srv.URL, httpClient: srv.Client(), tokenFile: tokenFile}
	if _, err := c.run(context.Background(), "ctx-1", "hi"); err != nil {
		t.Fatal(err)
	}
	// The kubelet rotates a projected token in place: every call reads the current one.
	if err := os.WriteFile(tokenFile, []byte("rotated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.run(context.Background(), "ctx-1", "hi"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "Bearer first" || got[1] != "Bearer rotated" {
		t.Errorf("Authorization = %q", got)
	}
}
