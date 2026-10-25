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
	"encoding/json"
	"net/http"
	"strings"
)

// Task ids across sessions. An A2A task lives in the runtime that created it: for a
// session-scoped agent, one session's sandbox (or kagent AgentInstance). A task call — GetTask,
// CancelTask, SubscribeToTask, or their v0.3 names — carries only the task's id, no contextId, so
// nothing on the request says which session to route it to. The router therefore scopes the ids
// it hands out: every task id in a reply leaves as "agentidp:<session>:<id>", and a request's
// scoped ids come back to the runtime as the bare id. The ext-proc reads the session off a scoped
// id to stamp the session header on a task call (pkg/gatewayextproc's scopedTaskSession, which
// must agree with this format), and the router checks that the session belongs to the calling
// agent before proxying. No state is kept: the id carries the route.

// TaskIDPrefix marks a task id the router scoped to a session.
const TaskIDPrefix = "agentidp:"

// ScopeTaskID returns id scoped to session.
func ScopeTaskID(session, id string) string {
	if id == "" || strings.HasPrefix(id, TaskIDPrefix) {
		return id
	}
	return TaskIDPrefix + session + ":" + id
}

// UnscopeTaskID splits a scoped task id into its session and the runtime's own id; ok is false
// for an id the router did not scope.
func UnscopeTaskID(id string) (session, raw string, ok bool) {
	rest, found := strings.CutPrefix(id, TaskIDPrefix)
	if !found {
		return "", "", false
	}
	session, raw, ok = strings.Cut(rest, ":")
	return session, raw, ok && session != "" && raw != ""
}

// taskMethods are the A2A calls addressed by a task id (params.id), in both protocol versions.
var taskMethods = map[string]bool{
	"tasks/get": true, "tasks/cancel": true, "tasks/resubscribe": true,
	"GetTask": true, "CancelTask": true, "SubscribeToTask": true,
}

// sendMethods are the A2A calls that start or continue a turn, in both protocol versions.
var sendMethods = map[string]bool{
	"message/send": true, "message/stream": true,
	"SendMessage": true, "SendStreamingMessage": true,
}

// errTaskScope reports a request whose task ids name a session other than the one it is being
// routed to.
type errTaskScope struct{ id string }

func (e errTaskScope) Error() string {
	return "task " + e.id + " belongs to another conversation"
}

// unscopeRequest rewrites a JSON-RPC request's task ids for the runtime of session: params.id on
// a task call, and a sent message's taskId and referenceTaskIds. An id scoped to another session
// is an error; a bare id passes through (the runtime answers for it).
func unscopeRequest(body []byte, session string) ([]byte, error) {
	envelope, err := decodeObject(body)
	if err != nil {
		return body, nil // not ours to judge: the upstream answers the parse error
	}
	params, _ := envelope["params"].(map[string]any)
	if params == nil {
		return body, nil
	}
	unscope := func(v any) (any, error) {
		id, isString := v.(string)
		if !isString {
			return v, nil
		}
		s, raw, ok := UnscopeTaskID(id)
		if !ok {
			return v, nil
		}
		if s != session {
			return nil, errTaskScope{id: id}
		}
		return raw, nil
	}
	method, _ := envelope["method"].(string)
	if taskMethods[method] {
		if params["id"], err = unscope(params["id"]); err != nil {
			return nil, err
		}
	}
	if msg, _ := params["message"].(map[string]any); msg != nil {
		if _, has := msg["taskId"]; has {
			if msg["taskId"], err = unscope(msg["taskId"]); err != nil {
				return nil, err
			}
		}
		if refs, _ := msg["referenceTaskIds"].([]any); refs != nil {
			for i := range refs {
				if refs[i], err = unscope(refs[i]); err != nil {
					return nil, err
				}
			}
		}
	}
	return json.Marshal(envelope)
}

// scopeResult scopes every task id in a JSON-RPC reply (or one streamed event) to session: a
// taskId or referenceTaskIds field anywhere, a v0.3 Task's id ("kind": "task"), a v1.0 Task's id
// under a "task" key, and the Task a v1.0 GetTask or CancelTask returns as its bare result.
func scopeResult(frame []byte, session, method string) []byte {
	if session == "" { // an agent's own tasks (the agent path): nothing to scope
		return frame
	}
	envelope, err := decodeObject(frame)
	if err != nil {
		return frame
	}
	result, _ := envelope["result"].(map[string]any)
	if result == nil {
		return frame
	}
	if method == "GetTask" || method == "CancelTask" {
		scopeID(result, session)
	}
	scopeValue(result, session, "")
	out, err := json.Marshal(envelope)
	if err != nil {
		return frame
	}
	return out
}

// decodeObject decodes a JSON object keeping numbers exact, so a request id survives re-encoding.
func decodeObject(b []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	return obj, nil
}

func scopeID(task map[string]any, session string) {
	if id, ok := task["id"].(string); ok {
		task["id"] = ScopeTaskID(session, id)
	}
}

func scopeValue(v any, session, key string) {
	switch val := v.(type) {
	case map[string]any:
		if val["kind"] == "task" || key == "task" {
			scopeID(val, session)
		}
		for k, child := range val {
			switch k {
			case "taskId":
				if id, ok := child.(string); ok {
					val[k] = ScopeTaskID(session, id)
				}
			case "referenceTaskIds":
				if ids, ok := child.([]any); ok {
					for i, id := range ids {
						if s, ok := id.(string); ok {
							ids[i] = ScopeTaskID(session, s)
						}
					}
				}
			default:
				scopeValue(child, session, k)
			}
		}
	case []any:
		for _, child := range val {
			scopeValue(child, session, key)
		}
	}
}

// scopingWriter scopes the task ids of whatever reply is written through it: each `data:` line
// of a server-sent-events reply as it passes (so a stream stays a stream), or a JSON reply whole
// once the handler is done (finish).
type scopingWriter struct {
	http.ResponseWriter
	session, method string
	decided, sse    bool
	status          int
	buf             bytes.Buffer
	// tasks are the states the reply carried, latest per task (TaskObserver).
	tasks map[string]string
}

// note records the task states frame carries.
func (s *scopingWriter) note(frame []byte) {
	for _, t := range frameTasks(frame, s.method) {
		if s.tasks == nil {
			s.tasks = map[string]string{}
		}
		s.tasks[t.ID] = t.State
	}
}

// seen answers the tasks the reply carried.
func (s *scopingWriter) seen() []TaskState {
	out := make([]TaskState, 0, len(s.tasks))
	for id, st := range s.tasks {
		out = append(out, TaskState{ID: id, State: st})
	}
	return out
}

func newScopingWriter(w http.ResponseWriter, session, method string) *scopingWriter {
	return &scopingWriter{ResponseWriter: w, session: session, method: method}
}

func (s *scopingWriter) WriteHeader(code int) {
	if s.decided {
		return
	}
	s.decided, s.status = true, code
	s.sse = strings.HasPrefix(s.Header().Get("Content-Type"), "text/event-stream")
	if s.sse {
		s.ResponseWriter.WriteHeader(code)
	}
}

func (s *scopingWriter) Write(b []byte) (int, error) {
	if !s.decided {
		s.WriteHeader(http.StatusOK)
	}
	s.buf.Write(b)
	if s.sse {
		for {
			line, err := s.buf.ReadBytes('\n')
			if err != nil { // no full line yet: keep it for the next write
				rest := append([]byte(nil), line...)
				s.buf.Reset()
				s.buf.Write(rest)
				break
			}
			if _, err := s.ResponseWriter.Write(s.scopeLine(line)); err != nil {
				return 0, err
			}
		}
	}
	return len(b), nil
}

func (s *scopingWriter) scopeLine(line []byte) []byte {
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return line
	}
	s.note(bytes.TrimSpace(data))
	scoped := scopeResult(bytes.TrimSpace(data), s.session, s.method)
	return append(append([]byte("data: "), scoped...), '\n')
}

// Flush passes a stream's events on as they arrive.
func (s *scopingWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok && s.sse {
		f.Flush()
	}
}

// finish writes a buffered JSON reply, scoped, and whatever partial line a stream ended on.
func (s *scopingWriter) finish() {
	if !s.decided {
		return
	}
	if s.sse {
		if s.buf.Len() > 0 {
			_, _ = s.ResponseWriter.Write(s.scopeLine(s.buf.Bytes()))
		}
		return
	}
	s.note(bytes.TrimSpace(s.buf.Bytes()))
	body := scopeResult(bytes.TrimSpace(s.buf.Bytes()), s.session, s.method)
	s.Header().Del("Content-Length")
	s.ResponseWriter.WriteHeader(s.status)
	_, _ = s.ResponseWriter.Write(body)
}
