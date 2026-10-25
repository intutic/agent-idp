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

package sessionrouter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

type fakeTasks struct {
	mu   sync.Mutex
	seen []TaskState
}

func (f *fakeTasks) Observe(_ context.Context, _, _ string, tasks []TaskState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, tasks...)
}

func (f *fakeTasks) states() []TaskState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.seen)
}

func TestFrameTasks(t *testing.T) {
	for _, tc := range []struct {
		name, frame, method string
		want                []TaskState
	}{
		{"v0.3 task", `{"result":{"kind":"task","id":"t1","status":{"state":"working"}}}`, "message/send", []TaskState{{"t1", "working"}}},
		{"v0.3 status update", `{"result":{"kind":"status-update","taskId":"t1","status":{"state":"completed"}}}`,
			"message/stream", []TaskState{{"t1", "completed"}}},
		{"v1.0 task", `{"result":{"task":{"id":"t1","status":{"state":"TASK_STATE_INPUT_REQUIRED"}}}}`, "SendMessage", []TaskState{{"t1", "input-required"}}},
		{"v1.0 status update", `{"result":{"statusUpdate":{"taskId":"t1","status":{"state":"TASK_STATE_CANCELED"}}}}`,
			"SendStreamingMessage", []TaskState{{"t1", "canceled"}}},
		{"v1.0 GetTask", `{"result":{"id":"t1","status":{"state":"TASK_STATE_FAILED"}}}`, "GetTask", []TaskState{{"t1", "failed"}}},
		{"a message", `{"result":{"kind":"message","messageId":"m"}}`, "message/send", nil},
		{"an error", `{"error":{"code":-32001,"message":"no"}}`, "tasks/get", nil},
		{"not JSON", `nope`, "message/send", nil},
	} {
		if got := frameTasks([]byte(tc.frame), tc.method); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRouter_ObservesTheTasksARepliesCarries(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"kind\":\"task\",\"id\":\"t1\",\"status\":{\"state\":\"submitted\"}}}\n\n")
		_, _ = io.WriteString(w,
			"data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"kind\":\"status-update\",\"taskId\":\"t1\",\"status\":{\"state\":\"working\"}}}\n\n")
	}))
	defer upstream.Close()
	tasks := &fakeTasks{}
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: upstream.URL}}}, Tasks: tasks}
	r.ServeHTTP(httptest.NewRecorder(), sessionRequest(`{"jsonrpc":"2.0","id":1,"method":"message/stream"}`))
	// The latest state per task, by the harness's own id (not the scoped one the caller sees).
	if got := tasks.states(); !slices.Equal(got, []TaskState{{"t1", "working"}}) {
		t.Errorf("observed %v", got)
	}
}

func TestRouter_CheckTasks(t *testing.T) {
	var asked []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params struct {
				ID string `json:"id"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		asked = append(asked, req.Params.ID)
		w.Header().Set("Content-Type", "application/json")
		if req.Params.ID == "done" {
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":"x","result":{"kind":"task","id":"done","status":{"state":"completed"}}}`)
			return
		}
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":"x","error":{"code":-32001,"message":"task not found"}}`)
	}))
	defer upstream.Close()
	tasks := &fakeTasks{}
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Endpoint: upstream.URL, Agent: "my-agent"}}}, Tasks: tasks}
	r.CheckTasks(context.Background(), "team-a", "my-agent", "my-agent-session-abc123", []string{"done", "forgotten"})
	if !slices.Equal(asked, []string{"done", "forgotten"}) {
		t.Errorf("the harness was asked about %v", asked)
	}
	got := tasks.states()
	slices.SortFunc(got, func(a, b TaskState) int { return strings.Compare(a.ID, b.ID) })
	if !slices.Equal(got, []TaskState{{"done", "completed"}, {"forgotten", StateGone}}) {
		t.Errorf("observed %v", got)
	}

	// A session that ended takes its tasks with it.
	tasks = &fakeTasks{}
	r = &Router{Resolver: &fakeResolver{targets: []Target{{Ended: true}}}, Tasks: tasks}
	r.CheckTasks(context.Background(), "team-a", "my-agent", "my-agent-session-abc123", []string{"t1"})
	if got := tasks.states(); !slices.Equal(got, []TaskState{{"t1", StateGone}}) {
		t.Errorf("ended session: observed %v", got)
	}
}
