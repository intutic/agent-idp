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

package apiserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gatewayextproc"
)

// SessionBroker opens a conversation for the API the way the gateway opens one
// (internal/controller.GatewayExtProcSessionBroker): its AgentSession, owned by its caller.
type SessionBroker interface {
	EnsureSession(ctx context.Context, namespace, agentName, contextID string, caller gatewayextproc.Caller) (string, error)
}

// TaskSummary is one turn of a conversation.
type TaskSummary struct {
	ID       string         `json:"id"`
	State    string         `json:"state"`
	Text     string         `json:"text,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// TaskEvent is one step of a streamed turn.
type TaskEvent struct {
	TaskID   string         `json:"taskId,omitempty"`
	State    string         `json:"state,omitempty"`
	Kind     string         `json:"kind"`
	Text     string         `json:"text,omitempty"`
	Seq      int64          `json:"seq,omitempty"`
	Final    bool           `json:"final,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// SessionUsage is a conversation's metered usage.
type SessionUsage struct {
	Namespace      string `json:"namespace"`
	Session        string `json:"session"`
	Model          string `json:"model,omitempty"`
	TokensIn       int64  `json:"tokensIn"`
	TokensOut      int64  `json:"tokensOut"`
	USDCost        string `json:"usdCost,omitempty"`
	SandboxSeconds int64  `json:"sandboxSeconds"`
	A2ACalls       int64  `json:"a2aCalls"`
}

// identity is who a bearer token says its caller is, as the gateway records a conversation's
// owner (AgentSession spec.caller): the JWT's issuer and subject. The token is already
// authenticated; an opaque one names no one.
func identity(token string) gatewayextproc.Caller {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return gatewayextproc.Caller{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return gatewayextproc.Caller{}
	}
	var claims struct {
		Iss string `json:"iss"`
		Sub string `json:"sub"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return gatewayextproc.Caller{}
	}
	return gatewayextproc.Caller{Issuer: claims.Iss, Subject: claims.Sub}
}

// may reports whether the caller may verb agentsessions in namespace.
func (s *Server) may(ctx context.Context, c *caller, namespace, verb string) (bool, error) {
	review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: namespace, Verb: verb, Group: platformv1beta1.GroupVersion.Group, Resource: "agentsessions",
		},
	}}
	if err := c.client.Create(ctx, review); err != nil {
		return false, err
	}
	return review.Status.Allowed, nil
}

func newID() string { return rand.Text() }

func (s *Server) writable() error {
	if s.Client == nil || s.Sessions == nil {
		return &requestError{status: http.StatusNotImplemented, msg: "this platform API serves no conversations (no session broker)"}
	}
	return nil
}

// createSession opens a conversation with agent as the caller.
func (s *Server) createSession(ctx context.Context, c *caller, namespace, agent, contextID string) (*SessionSummary, error) {
	if err := s.writable(); err != nil {
		return nil, err
	}
	if namespace == "" || agent == "" {
		return nil, &requestError{status: http.StatusBadRequest, msg: "namespace and agent are required"}
	}
	allowed, err := s.may(ctx, c, namespace, "create")
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, &requestError{status: http.StatusForbidden, msg: fmt.Sprintf("%s may not create agentsessions in %s", c.user.Name, namespace)}
	}
	if err := c.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: agent}, &platformv1beta1.ManagedAgent{}); err != nil {
		return nil, err
	}
	if contextID == "" {
		contextID = newID()
	}
	name, err := s.Sessions.EnsureSession(ctx, namespace, agent, contextID, identity(c.token))
	if errors.Is(err, gatewayextproc.ErrOtherCaller) {
		return nil, &requestError{status: http.StatusForbidden, msg: err.Error()}
	}
	if err != nil {
		return nil, err
	}
	as := &platformv1beta1.AgentSession{}
	if err := s.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, as); err != nil {
		return nil, err
	}
	sum := sessionSummary(as)
	return &sum, nil
}

// conversation is the AgentSession the caller names, read as the caller.
func (s *Server) conversation(ctx context.Context, c *caller, namespace, name string) (*platformv1beta1.AgentSession, error) {
	if err := s.writable(); err != nil {
		return nil, err
	}
	if namespace == "" || name == "" {
		return nil, &requestError{status: http.StatusBadRequest, msg: "namespace and session are required"}
	}
	as := &platformv1beta1.AgentSession{}
	if err := c.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, as); err != nil {
		return nil, err
	}
	return as, nil
}

// gatewayCall sends one JSON-RPC call to the conversation's agent through the gateway, with the
// caller's own token.
func (s *Server) gatewayCall(ctx context.Context, c *caller, as *platformv1beta1.AgentSession, method string, params any, stream bool) (*http.Response, error) {
	if s.GatewayURL == "" {
		return nil, &requestError{status: http.StatusNotImplemented, msg: "this platform has no gateway to reach agents through"}
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": newID(), "method": method, "params": params})
	url := fmt.Sprintf("%s/a2a/%s/%s/", strings.TrimRight(s.GatewayURL, "/"), as.Namespace, as.Spec.AgentRef)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	hc := s.GatewayClient
	if hc == nil {
		hc = http.DefaultClient // no deadline: a turn takes as long as it takes, and ends with ctx
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, &requestError{status: http.StatusBadGateway, msg: "reaching the agent through the gateway: " + err.Error()}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		_ = resp.Body.Close()
		msg := fmt.Sprintf("the gateway refused your token (HTTP %d)", resp.StatusCode)
		if s.GatewayAudience != "" {
			msg += fmt.Sprintf(": send one for audience %s (kubectl create token <serviceaccount> --audience %s)", s.GatewayAudience, s.GatewayAudience)
		}
		return nil, &requestError{status: resp.StatusCode, msg: msg}
	}
	if resp.StatusCode != http.StatusOK {
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return nil, &requestError{status: http.StatusBadGateway, msg: fmt.Sprintf("the gateway answered HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))}
	}
	return resp, nil
}

// rpcReply is a JSON-RPC reply.
type rpcReply struct {
	Result map[string]any `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (r rpcReply) err() error {
	if r.Error == nil {
		return nil
	}
	status := http.StatusBadGateway
	if r.Error.Code == -32001 { // task not found
		status = http.StatusNotFound
	}
	return &requestError{status: status, msg: fmt.Sprintf("the agent answered %d: %s", r.Error.Code, r.Error.Message)}
}

// sendMessage sends one turn and hands each of its events to emit, until the task ends or
// waits for input.
func (s *Server) sendMessage(ctx context.Context, c *caller, namespace, session, text, taskID string, data map[string]any,
	emit func(TaskEvent) error) error {
	as, err := s.conversation(ctx, c, namespace, session)
	if err != nil {
		return err
	}
	if as.Status.EndedAt != nil {
		return &requestError{status: http.StatusConflict, msg: "the conversation has ended"}
	}
	if text == "" && data == nil {
		return &requestError{status: http.StatusBadRequest, msg: "text or data is required"}
	}
	if a, ok := data[gatewayextproc.ApprovalKey].(map[string]any); ok {
		return s.sendVerdict(ctx, c, as, taskID, a, emit)
	}
	parts := []any{}
	if text != "" {
		parts = append(parts, map[string]any{"kind": "text", "text": text})
	}
	if data != nil {
		parts = append(parts, map[string]any{"kind": "data", "data": data})
	}
	msg := map[string]any{"kind": "message", "role": "user", "messageId": newID(), "contextId": as.Spec.ContextID, "parts": parts}
	if taskID != "" {
		msg["taskId"] = taskID
	}
	resp, err := s.gatewayCall(ctx, c, as, "message/stream", map[string]any{"message": msg}, true)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		var reply rpcReply
		if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&reply); err != nil {
			return &requestError{status: http.StatusBadGateway, msg: "reading the agent's answer: " + err.Error()}
		}
		if err := reply.err(); err != nil {
			return err
		}
		ev := eventOf(reply.Result)
		ev.Final = true
		return emit(ev)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 32<<20)
	for sc.Scan() {
		line, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		var reply rpcReply
		if json.Unmarshal([]byte(strings.TrimSpace(line)), &reply) != nil {
			continue
		}
		if err := reply.err(); err != nil {
			return err
		}
		ev := eventOf(reply.Result)
		if err := emit(ev); err != nil || ev.Final {
			return err
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return &requestError{status: http.StatusBadGateway, msg: "reading the agent's stream: " + err.Error()}
	}
	return nil
}

// sendVerdict decides the approval a task waits on, as the caller (DecideApproval's path), and
// answers the task as it now stands: still waiting until the request is decided.
func (s *Server) sendVerdict(ctx context.Context, c *caller, as *platformv1beta1.AgentSession, taskID string, a map[string]any, emit func(TaskEvent) error) error {
	str := func(k string) string { v, _ := a[k].(string); return v }
	verdict := map[string]string{"approve": "Approve", "deny": "Deny"}[strings.ToLower(str("verdict"))]
	key := client.ObjectKey{Namespace: str("namespace"), Name: str("name")}
	if key.Name == "" || verdict == "" {
		return &requestError{status: http.StatusBadRequest, msg: `an agentidp.approval needs "name" and "verdict" ("approve" or "deny")`}
	}
	if key.Namespace == "" {
		key.Namespace = as.Namespace
	}
	ar := &platformv1beta1.ApprovalRequest{}
	if err := c.client.Get(ctx, key, ar); err != nil {
		return err
	}
	if ar.Namespace != as.Namespace || ar.Spec.AgentRef != as.Spec.AgentRef {
		return &requestError{status: http.StatusBadRequest, msg: fmt.Sprintf("ApprovalRequest %s is not one of this conversation's agent's", key)}
	}
	out, err := s.decide(ctx, c, key, Decision{Verdict: verdict, Comment: str("comment")})
	if err != nil {
		return err
	}
	return emit(TaskEvent{TaskID: taskID, State: "input-required", Kind: "status", Final: true,
		Text:     fmt.Sprintf("your %s of %s is recorded; the task goes on once the request is decided", strings.ToLower(verdict), key),
		Metadata: map[string]any{gatewayextproc.ApprovalKey: map[string]any{"namespace": out.Namespace, "name": out.Name, "verdict": verdict, "by": c.user.Name}}})
}

// partsText joins the text parts of a message or artifact.
func partsText(v any) string {
	m, _ := v.(map[string]any)
	parts, _ := m["parts"].([]any)
	var b strings.Builder
	for _, p := range parts {
		if pm, ok := p.(map[string]any); ok {
			if t, ok := pm["text"].(string); ok {
				b.WriteString(t)
			}
		}
	}
	return b.String()
}

func waitsOrEnded(state string) bool {
	switch state {
	case "completed", "canceled", "failed", "rejected", "input-required", "auth-required":
		return true
	}
	return false
}

// eventOf reads one A2A v0.3 result (a task, a status or artifact update, or a message).
func eventOf(res map[string]any) TaskEvent {
	str := func(m map[string]any, k string) string { v, _ := m[k].(string); return v }
	status, _ := res["status"].(map[string]any)
	ev := TaskEvent{State: str(status, "state")}
	switch res["kind"] {
	case "task":
		ev.TaskID, ev.Kind, ev.Text = str(res, "id"), "status", partsText(status["message"])
		ev.Metadata, _ = res["metadata"].(map[string]any)
		ev.Final = waitsOrEnded(ev.State)
	case "status-update":
		ev.TaskID, ev.Kind, ev.Text = str(res, "taskId"), "status", partsText(status["message"])
		msg, _ := status["message"].(map[string]any)
		if md, ok := msg["metadata"].(map[string]any); ok {
			if k, ok := md["agentidp.event"].(string); ok {
				ev.Kind = k
			}
			if seq, ok := md["agentidp.seq"].(float64); ok {
				ev.Seq = int64(seq)
			}
			ev.Metadata = md
		}
		final, _ := res["final"].(bool)
		ev.Final = final || waitsOrEnded(ev.State)
	case "artifact-update":
		ev.TaskID, ev.Kind, ev.Text = str(res, "taskId"), "artifact", partsText(res["artifact"])
	default: // a message: the whole answer of a turn that ran as no task
		ev.Kind, ev.Text, ev.Final = "text", partsText(res), true
	}
	return ev
}

// taskCall is tasks/get or tasks/cancel on one of the conversation's tasks.
func (s *Server) taskCall(ctx context.Context, c *caller, namespace, session, method, taskID string) (*TaskSummary, error) {
	as, err := s.conversation(ctx, c, namespace, session)
	if err != nil {
		return nil, err
	}
	if taskID == "" {
		return nil, &requestError{status: http.StatusBadRequest, msg: "task_id is required"}
	}
	resp, err := s.gatewayCall(ctx, c, as, method, map[string]any{"id": taskID}, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var reply rpcReply
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&reply); err != nil {
		return nil, &requestError{status: http.StatusBadGateway, msg: "reading the agent's answer: " + err.Error()}
	}
	if err := reply.err(); err != nil {
		return nil, err
	}
	ev := eventOf(reply.Result)
	t := &TaskSummary{ID: ev.TaskID, State: ev.State, Text: ev.Text, Metadata: ev.Metadata}
	if t.State == "completed" {
		// The answer is the task's artifacts (or, from a harness that keeps none, its status).
		arts, _ := reply.Result["artifacts"].([]any)
		var b strings.Builder
		for _, a := range arts {
			b.WriteString(partsText(a))
		}
		if b.Len() > 0 {
			t.Text = b.String()
		}
	}
	return t, nil
}

// endSession ends a conversation the caller owns, or may delete.
func (s *Server) endSession(ctx context.Context, c *caller, namespace, name string) (*SessionSummary, error) {
	as, err := s.conversation(ctx, c, namespace, name)
	if err != nil {
		return nil, err
	}
	owner, me := as.Spec.Caller, identity(c.token)
	if owner == nil || me.IsZero() || owner.Issuer != me.Issuer || owner.Subject != me.Subject {
		allowed, err := s.may(ctx, c, namespace, "delete")
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, &requestError{status: http.StatusForbidden, msg: "the conversation belongs to another caller, and " + c.user.Name + " may not delete agentsessions in " + namespace}
		}
	}
	if as.Status.EndedAt == nil {
		// Ending is the reconciler's: with endedAt set, it releases the sandbox.
		patch, _ := json.Marshal(map[string]any{"status": map[string]any{"endedAt": metav1.NewTime(s.now().Truncate(time.Second))}})
		if err := s.Client.Status().Patch(ctx, as, client.RawPatch(types.MergePatchType, patch)); err != nil {
			return nil, err
		}
	}
	sum := sessionSummary(as)
	return &sum, nil
}

// sessionUsage is a conversation's metered usage, under its agent's model.
func (s *Server) sessionUsage(ctx context.Context, c *caller, namespace, name string) (*SessionUsage, error) {
	as, err := s.conversation(ctx, c, namespace, name)
	if err != nil {
		return nil, err
	}
	u := &SessionUsage{Namespace: namespace, Session: name, TokensIn: as.Status.Usage.TokensIn, TokensOut: as.Status.Usage.TokensOut,
		SandboxSeconds: as.Status.Usage.SandboxSeconds, A2ACalls: as.Status.Usage.A2ACalls}
	if as.Status.Usage.USDCost != nil {
		u.USDCost = as.Status.Usage.USDCost.String()
	}
	ma := &platformv1beta1.ManagedAgent{}
	if err := s.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: as.Spec.AgentRef}, ma); err == nil {
		u.Model = ma.Spec.Model.Model
	}
	return u, nil
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request, c *caller) {
	var in struct {
		Namespace string `json:"namespace"`
		Agent     string `json:"agent"`
		ContextID string `json:"contextId"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "decoding the session: "+err.Error())
		return
	}
	out, err := s.createSession(r.Context(), c, in.Namespace, in.Agent, in.ContextID)
	if err != nil {
		writeFailure(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(out)
}

// handleSendMessage streams the turn as server-sent events, one TaskEvent per event; a failure
// before the first event is an HTTP error, after it an "error" event.
func (s *Server) handleSendMessage(w http.ResponseWriter, r *http.Request, c *caller) {
	var in struct {
		Text   string         `json:"text"`
		TaskID string         `json:"taskId"`
		Data   map[string]any `json:"data"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "decoding the message: "+err.Error())
		return
	}
	started := false
	err := s.sendMessage(r.Context(), c, r.PathValue("namespace"), r.PathValue("name"), in.Text, in.TaskID, in.Data, func(ev TaskEvent) error {
		if !started {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			started = true
		}
		b, _ := json.Marshal(ev)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return err
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		return nil
	})
	switch {
	case err == nil:
	case !started:
		writeFailure(w, err)
	default:
		b, _ := json.Marshal(map[string]string{"error": err.Error()})
		_, _ = fmt.Fprintf(w, "event: error\ndata: %s\n\n", b)
	}
}

func (s *Server) handleTask(method string) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, c *caller) {
		out, err := s.taskCall(r.Context(), c, r.PathValue("namespace"), r.PathValue("name"), method, r.PathValue("task"))
		if err != nil {
			writeFailure(w, err)
			return
		}
		writeJSON(w, out)
	}
}

func (s *Server) handleEndSession(w http.ResponseWriter, r *http.Request, c *caller) {
	out, err := s.endSession(r.Context(), c, r.PathValue("namespace"), r.PathValue("name"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, out)
}

func (s *Server) handleSessionUsage(w http.ResponseWriter, r *http.Request, c *caller) {
	out, err := s.sessionUsage(r.Context(), c, r.PathValue("namespace"), r.PathValue("name"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, out)
}
