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
	"context"
	"encoding/json"
	"fmt"
	"strings"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"

	"github.com/intutic/agent-idp/pkg/guardrails"
)

// ApprovalKey is the data part a caller sends on a task that waits for an approval, to decide
// it: {"agentidp.approval": {"namespace", "name", "verdict": "approve" | "deny", "comment"}},
// the ApprovalRequest the task's status names (contract 0.3, §3a).
const ApprovalKey = "agentidp.approval"

// Verdict is a caller's decision on one ApprovalRequest.
type Verdict struct {
	Namespace, Name string
	// Verdict is "Approve" or "Deny".
	Verdict string
	Comment string
}

// Verdicts records a caller's decision on an ApprovalRequest of the agent the request is for
// (internal/controller.GatewayExtProcApprovalDecider). Its error is the caller's to read.
type Verdicts interface {
	Decide(ctx context.Context, caller Caller, namespace, agent string, v Verdict) error
}

// approvalVerdict reads a send whose message carries an approval verdict (v0.3 or v1.0 parts).
func approvalVerdict(body []byte) (v Verdict, id json.RawMessage, method, taskID, contextID string, ok bool) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Message struct {
				TaskID    string           `json:"taskId"`
				ContextID string           `json:"contextId"`
				Parts     []map[string]any `json:"parts"`
			} `json:"message"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &req) != nil || !sendMethods[req.Method] {
		return v, nil, "", "", "", false
	}
	for _, p := range req.Params.Message.Parts {
		data, _ := p["data"].(map[string]any)
		if inner, ok := data["data"].(map[string]any); ok && p["kind"] == nil { // v1.0: {"data": {"data": {...}}}
			data = inner
		}
		a, found := data[ApprovalKey].(map[string]any)
		if !found {
			continue
		}
		str := func(k string) string { s, _ := a[k].(string); return s }
		v = Verdict{Namespace: str("namespace"), Name: str("name"), Comment: str("comment")}
		switch strings.ToLower(str("verdict")) {
		case "approve", "approved":
			v.Verdict = "Approve"
		case "deny", "denied":
			v.Verdict = "Deny"
		}
		return v, req.ID, req.Method, req.Params.Message.TaskID, req.Params.Message.ContextID, true
	}
	return v, nil, "", "", "", false
}

// answerVerdict records the verdict a send carries and answers it: the task, still waiting
// until the ApprovalRequest is decided (one approval may need more than one approver), or a
// JSON-RPC error saying why the verdict was refused.
func (s *Server) answerVerdict(ctx context.Context, state *streamState, body []byte) (*extprocv3.ProcessingResponse, bool) {
	v, id, method, taskID, contextID, ok := approvalVerdict(body)
	if !ok || s.Verdicts == nil {
		return nil, false
	}
	stream := method == "message/stream" || method == "SendStreamingMessage"
	var err error
	switch {
	case v.Namespace == "" || v.Name == "" || v.Verdict == "":
		err = fmt.Errorf(`an %s part needs "namespace", "name" and "verdict" ("approve" or "deny")`, ApprovalKey)
	case taskID == "":
		err = fmt.Errorf("a verdict is sent on the task that waits for it: set the message's taskId")
	default:
		err = s.Verdicts.Decide(ctx, state.caller, state.namespace, state.name, v)
	}
	if err != nil {
		s.recordDecision(ctx, state, guardrails.DirectionRequest, VerdictCallerRefused, "approval.verdict", err.Error())
		return jsonRPCAnswer(stream, rpcError(id, -32602, err.Error())), true
	}
	s.recordDecision(ctx, state, guardrails.DirectionRequest, "APPROVAL_DECIDED", "approval.verdict",
		fmt.Sprintf("%s on %s/%s by %s", v.Verdict, v.Namespace, v.Name, state.caller))
	text := fmt.Sprintf("your %s of %s/%s is recorded; the task goes on once the request is decided", strings.ToLower(v.Verdict), v.Namespace, v.Name)
	meta := map[string]any{ApprovalKey: map[string]any{"namespace": v.Namespace, "name": v.Name, "verdict": v.Verdict, "by": state.caller.Subject}}
	v1 := !strings.Contains(method, "/")
	status := map[string]any{"state": "input-required", "message": map[string]any{"kind": "message", "role": "agent", "messageId": "agentidp-verdict",
		"taskId": taskID, "contextId": contextID, "parts": []any{map[string]any{"kind": "text", "text": text}}, "metadata": meta}}
	if v1 {
		status = map[string]any{"state": "TASK_STATE_INPUT_REQUIRED", "message": map[string]any{"role": "ROLE_AGENT", "messageId": "agentidp-verdict",
			"taskId": taskID, "contextId": contextID, "parts": []any{map[string]any{"text": text}}, "metadata": meta}}
	}
	var result map[string]any
	switch {
	case stream && v1:
		result = map[string]any{"statusUpdate": map[string]any{"taskId": taskID, "contextId": contextID, "status": status}}
	case stream:
		result = map[string]any{"kind": "status-update", "taskId": taskID, "contextId": contextID, "final": true, "status": status}
	case v1:
		result = map[string]any{"task": map[string]any{"id": taskID, "contextId": contextID, "status": status}}
	default:
		result = map[string]any{"kind": "task", "id": taskID, "contextId": contextID, "status": status}
	}
	out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": orNull(id), "result": result})
	return jsonRPCAnswer(stream, out), true
}

func orNull(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func rpcError(id json.RawMessage, code int, message string) []byte {
	out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": orNull(id), "error": map[string]any{"code": code, "message": message}})
	return out
}

// jsonRPCAnswer answers a request from the ext-proc itself: one JSON document, or that document
// as the one event of a stream when the client asked for one.
func jsonRPCAnswer(stream bool, doc []byte) *extprocv3.ProcessingResponse {
	contentType, body := "application/json", doc
	if stream {
		contentType, body = "text/event-stream", append(append([]byte("data: "), doc...), '\n', '\n')
	}
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_ImmediateResponse{
			ImmediateResponse: &extprocv3.ImmediateResponse{
				Status: &typev3.HttpStatus{Code: typev3.StatusCode_OK},
				Headers: &extprocv3.HeaderMutation{SetHeaders: []*corev3.HeaderValueOption{
					{Header: &corev3.HeaderValue{Key: "content-type", RawValue: []byte(contentType)}},
				}},
				Body:    body,
				Details: "agentidp-gatewayextproc-verdict",
			},
		},
	}
}
