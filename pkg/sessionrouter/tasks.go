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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
)

// TaskState is a task the router saw in a reply, by the harness's own id, and its state ("working",
// "completed", ... the v0.3 spelling; StateGone for a task the harness no longer knows).
type TaskState struct {
	ID, State string
}

// StateGone is the state of a task its harness answers "task not found" for, or whose session
// ended.
const StateGone = "gone"

// Ended reports a task that will not run again.
func (t TaskState) Ended() bool {
	switch t.State {
	case "completed", "canceled", "failed", "rejected", StateGone:
		return true
	}
	return false
}

// TaskObserver is told the states of the tasks each routed reply carried: the platform keeps the
// running ones on the session (AgentSession's active-tasks annotation), so a turn sent without
// waiting keeps its sandbox while no one watches it. Implementations never fail the request.
type TaskObserver interface {
	Observe(ctx context.Context, namespace, session string, tasks []TaskState)
}

// normState is a task state in the v0.3 spelling, whichever version the reply spoke.
func normState(s string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(s, "TASK_STATE_")), "_", "-")
}

func stateOf(status any) string {
	st, _ := status.(map[string]any)
	s, _ := st["state"].(string)
	return normState(s)
}

// frameTasks reads the task states one JSON-RPC reply (or streamed event) carries: a Task (v0.3
// "kind": "task"; v1.0 under "task", or the bare result of GetTask and CancelTask), or a status
// update (v0.3 "kind": "status-update"; v1.0 under "statusUpdate").
func frameTasks(frame []byte, method string) []TaskState {
	var envelope struct {
		Result map[string]any `json:"result"`
	}
	if json.Unmarshal(frame, &envelope) != nil || envelope.Result == nil {
		return nil
	}
	res := envelope.Result
	var out []TaskState
	add := func(id any, status any) {
		if s, ok := id.(string); ok && s != "" {
			if st := stateOf(status); st != "" {
				out = append(out, TaskState{ID: s, State: st})
			}
		}
	}
	switch {
	case res["kind"] == "task", method == "GetTask" || method == "CancelTask":
		add(res["id"], res["status"])
	case res["kind"] == "status-update":
		add(res["taskId"], res["status"])
	}
	if t, ok := res["task"].(map[string]any); ok {
		add(t["id"], t["status"])
	}
	if u, ok := res["statusUpdate"].(map[string]any); ok {
		add(u["taskId"], u["status"])
	}
	return out
}

// CheckTasks asks session's harness for each task, through the router itself (so every route,
// translation and the gRPC bridge apply), and tells Tasks what it answered: the platform's way to
// notice a task that ended with no one watching. A task the harness does not know, or a session
// that ended, is StateGone.
func (r *Router) CheckTasks(ctx context.Context, namespace, agent, session string, ids []string) {
	if r.Tasks == nil {
		return
	}
	var gone []TaskState
	for _, id := range ids {
		body := fmt.Appendf(nil, `{"jsonrpc":"2.0","id":"agentidp-check","method":"tasks/get","params":{"id":%q}}`, ScopeTaskID(session, id))
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(SessionHeader, session)
		req.Header.Set(AgentHeader, namespace+"/"+agent)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req) // a task it answers reaches Tasks through the reply's own path
		var reply struct {
			Error *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &reply)
		if rec.Code == http.StatusGone || (reply.Error != nil && reply.Error.Code == taskNotFound) {
			gone = append(gone, TaskState{ID: id, State: StateGone})
		}
	}
	if len(gone) > 0 {
		r.Tasks.Observe(ctx, namespace, session, gone)
	}
}
