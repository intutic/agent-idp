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
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// fakeA2A is the kagent-controller side of the bridge: it echoes the text it received, tagged
// with the principal metadata it saw, or refuses a contextId that names no Session it knows.
type fakeA2A struct {
	a2apb.UnimplementedA2AServiceServer
	knownInstance  string
	answerWithTask bool
	// endWithTask ends the task stream as kagent 1.0.0-alpha4 does: with the terminal Task
	// itself instead of a completed status update.
	endWithTask bool
	// notAccepted refuses that many sends first, as kagent 1.0.0-alpha4 does while an
	// instance's runtime cannot take input yet.
	notAccepted int
	// unknownTasks answers every task call NotFound.
	unknownTasks bool
	sends        int
	lastMD       metadata.MD
	lastMsg      *a2apb.Message
	lastTenant   string
}

// terminal is the stream's last event: a completed status update, or with endWithTask the
// completed Task carrying the reply.
func (f *fakeA2A) terminal(text string) *a2apb.StreamResponse {
	done := &a2apb.TaskStatus{State: a2apb.TaskState_TASK_STATE_COMPLETED}
	if f.endWithTask {
		return &a2apb.StreamResponse{Payload: &a2apb.StreamResponse_Task{Task: &a2apb.Task{Id: "task-1", ContextId: "kagent-ctx", Status: done,
			Artifacts: []*a2apb.Artifact{{ArtifactId: "art-1", Parts: []*a2apb.Part{{Content: &a2apb.Part_Text{Text: "mockllm-echo: " + text}}}}}}}}
	}
	return &a2apb.StreamResponse{Payload: &a2apb.StreamResponse_StatusUpdate{StatusUpdate: &a2apb.TaskStatusUpdateEvent{TaskId: "task-1", ContextId: "kagent-ctx",
		Status: done}}}
}

// SendStreamingMessage is what the bridge calls: either one Message event, or — as kagent's
// ADK runtime does — a working status, the reply as an artifact update, and a completed status.
func (f *fakeA2A) SendStreamingMessage(
	req *a2apb.SendMessageRequest, stream grpc.ServerStreamingServer[a2apb.StreamResponse],
) error {
	f.lastMD, _ = metadata.FromIncomingContext(stream.Context())
	f.lastMsg, f.lastTenant = req.GetMessage(), req.GetTenant()
	if req.GetMessage().GetContextId() != f.knownInstance {
		return status.Error(codes.NotFound, "no such session")
	}
	if f.sends++; f.sends <= f.notAccepted {
		st, _ := status.New(codes.FailedPrecondition, "input was not accepted; retry after the instance becomes available").
			WithDetails(&errdetails.ErrorInfo{Reason: "UNSUPPORTED_OPERATION", Domain: "a2a-protocol.org",
				Metadata: map[string]string{"reason": "KAGENT_SEND_NOT_ACCEPTED", "retryAfterMs": "1"}})
		return st.Err()
	}
	var text strings.Builder
	for _, p := range req.GetMessage().GetParts() {
		if t, ok := p.GetContent().(*a2apb.Part_Text); ok {
			text.WriteString(t.Text)
		}
	}
	if f.answerWithTask {
		for _, ev := range []*a2apb.StreamResponse{
			{Payload: &a2apb.StreamResponse_StatusUpdate{StatusUpdate: &a2apb.TaskStatusUpdateEvent{TaskId: "task-1", ContextId: "kagent-ctx",
				Status: &a2apb.TaskStatus{State: a2apb.TaskState_TASK_STATE_WORKING}}}},
			{Payload: &a2apb.StreamResponse_ArtifactUpdate{ArtifactUpdate: &a2apb.TaskArtifactUpdateEvent{TaskId: "task-1", ContextId: "kagent-ctx",
				Artifact: &a2apb.Artifact{ArtifactId: "art-1", Parts: []*a2apb.Part{{Content: &a2apb.Part_Text{Text: "mockllm-echo: "}}}}}}},
			{Payload: &a2apb.StreamResponse_ArtifactUpdate{ArtifactUpdate: &a2apb.TaskArtifactUpdateEvent{
				TaskId: "task-1", ContextId: "kagent-ctx", Append: true, LastChunk: true,
				Artifact: &a2apb.Artifact{ArtifactId: "art-1", Parts: []*a2apb.Part{{Content: &a2apb.Part_Text{Text: text.String()}}}}}}},
			f.terminal(text.String()),
		} {
			if err := stream.Send(ev); err != nil {
				return err
			}
		}
		return nil
	}
	md, _ := structpb.NewStruct(map[string]any{"servedBy": "actor-1"})
	return stream.Send(&a2apb.StreamResponse{Payload: &a2apb.StreamResponse_Message{Message: &a2apb.Message{
		MessageId: "reply-1", ContextId: "kagent-ctx", Role: a2apb.Role_ROLE_AGENT,
		Parts:    []*a2apb.Part{{Content: &a2apb.Part_Text{Text: "mockllm-echo: " + text.String()}}},
		Metadata: md,
	}}})
}

func (f *fakeA2A) SendMessage(ctx context.Context, req *a2apb.SendMessageRequest) (*a2apb.SendMessageResponse, error) {
	f.lastMD, _ = metadata.FromIncomingContext(ctx)
	f.lastMsg, f.lastTenant = req.GetMessage(), req.GetTenant()
	if req.GetMessage().GetContextId() != f.knownInstance {
		return nil, status.Error(codes.NotFound, "no such session")
	}
	if f.answerWithTask {
		return &a2apb.SendMessageResponse{Payload: &a2apb.SendMessageResponse_Task{Task: &a2apb.Task{Id: "task-1",
			Status: &a2apb.TaskStatus{State: a2apb.TaskState_TASK_STATE_COMPLETED}}}}, nil
	}
	var text strings.Builder
	for _, p := range req.GetMessage().GetParts() {
		if t, ok := p.GetContent().(*a2apb.Part_Text); ok {
			text.WriteString(t.Text)
		}
	}
	md, _ := structpb.NewStruct(map[string]any{"servedBy": "actor-1"})
	return &a2apb.SendMessageResponse{Payload: &a2apb.SendMessageResponse_Message{Message: &a2apb.Message{
		MessageId: "reply-1", ContextId: "kagent-ctx", Role: a2apb.Role_ROLE_AGENT,
		Parts:    []*a2apb.Part{{Content: &a2apb.Part_Text{Text: "mockllm-echo: " + text.String()}}},
		Metadata: md,
	}}}, nil
}

// GetTask returns a completed task whose reply is only in the history, as kagent does.
func (f *fakeA2A) GetTask(_ context.Context, req *a2apb.GetTaskRequest) (*a2apb.Task, error) {
	if f.unknownTasks {
		return nil, status.Error(codes.NotFound, "task not found")
	}
	return &a2apb.Task{Id: req.GetId(), ContextId: "kagent-ctx",
		Status: &a2apb.TaskStatus{State: a2apb.TaskState_TASK_STATE_COMPLETED},
		History: []*a2apb.Message{
			{MessageId: "u1", Role: a2apb.Role_ROLE_USER, Parts: []*a2apb.Part{{Content: &a2apb.Part_Text{Text: "hi"}}}},
			{MessageId: "a1", Role: a2apb.Role_ROLE_AGENT, Parts: []*a2apb.Part{{Content: &a2apb.Part_Text{Text: "mockllm-echo: hi"}}}},
		}}, nil
}

func startFakeA2A(t *testing.T) (*fakeA2A, string) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	svc := &fakeA2A{knownInstance: "inst-1"}
	srv := grpc.NewServer()
	a2apb.RegisterA2AServiceServer(srv, svc)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return svc, lis.Addr().String()
}

func grpcRequest(body string) *http.Request {
	req := sessionRequest(body)
	return req
}

func TestBridge_TranslatesMessageSendBothWays(t *testing.T) {
	svc, addr := startFakeA2A(t)
	r := &Router{
		Resolver: &fakeResolver{targets: []Target{{Kind: TargetA2AGRPC, Endpoint: "grpc://" + addr, InstanceID: "inst-1", Namespace: "team", Agent: "my-agent"}}},
		Bridge:   &A2ABridge{Endpoint: "grpc://" + addr, Principal: "agentidp-operator"},
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":"7","method":"message/send",`+
		`"params":{"message":{"role":"user","messageId":"m1","contextId":"ctx-a","parts":[{"kind":"text","text":"hello"}]}}}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		JSONRPC string `json:"jsonrpc"`
		ID      any    `json:"id"`
		Result  struct {
			Kind      string `json:"kind"`
			Role      string `json:"role"`
			ContextID string `json:"contextId"`
			MessageID string `json:"messageId"`
			Parts     []struct {
				Kind, Text string
			} `json:"parts"`
			Metadata map[string]any `json:"metadata"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("%v: %s", err, rec.Body.String())
	}
	if resp.ID != "7" || resp.Result.Kind != "message" || resp.Result.Role != "agent" || resp.Result.MessageID != "reply-1" {
		t.Errorf("envelope = %+v", resp)
	}
	if len(resp.Result.Parts) != 1 || resp.Result.Parts[0].Text != "mockllm-echo: hello" {
		t.Errorf("parts = %+v", resp.Result.Parts)
	}
	if resp.Result.ContextID != "ctx-a" {
		t.Errorf("contextId = %q, want the client's ctx-a kept (kagent's own id is per instance)", resp.Result.ContextID)
	}
	if resp.Result.Metadata["servedBy"] != "actor-1" {
		t.Errorf("metadata = %v", resp.Result.Metadata)
	}
	if got := svc.lastMD.Get(PrincipalHeader); len(got) != 1 || got[0] != "agentidp-operator" {
		t.Errorf("x-user-id = %v", got)
	}
	if got := svc.lastMD.Get("a2a-version"); len(got) != 1 || got[0] != "1.0" {
		t.Errorf("a2a-version = %v, want 1.0 (kagent 1.0.0 refuses a call without it)", got)
	}
	if svc.lastMsg.GetRole() != a2apb.Role_ROLE_USER || svc.lastMsg.GetMessageId() != "m1" ||
		svc.lastMsg.GetContextId() != "inst-1" || svc.lastTenant != "team/my-agent" {
		t.Errorf("forwarded message = %+v (the instance owns the context; the client's id must not be forwarded)", svc.lastMsg)
	}
}

func TestBridge_UnknownInstanceIs503AndOtherMethodsAreMethodNotFound(t *testing.T) {
	_, addr := startFakeA2A(t)
	r := &Router{
		Resolver: &fakeResolver{targets: []Target{{Kind: TargetA2AGRPC, Endpoint: "grpc://" + addr, InstanceID: "inst-unknown", Agent: "my-agent"}}},
		Bridge:   &A2ABridge{Endpoint: "grpc://" + addr},
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"message":{"parts":[{"kind":"text","text":"x"}]}}}`))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("unknown instance: status %d body %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":2,"method":"message/stream","params":{}}`))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("message/stream to an unknown instance must be 503 before any event: status %d body %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":3,"method":"agent/getAuthenticatedExtendedCard","params":{}}`))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"code":-32601`) {
		t.Fatalf("an unbridged method: status %d body %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":4,"method":"GetTask","params":{}}`))
	if !strings.Contains(rec.Body.String(), `"code":-32602`) {
		t.Fatalf("a task call without an id: status %d body %s", rec.Code, rec.Body.String())
	}
}

func TestBridge_SendsAgainWhileKagentHasNotAcceptedTheInput(t *testing.T) {
	svc, addr := startFakeA2A(t)
	svc.answerWithTask, svc.notAccepted = true, 3
	r := &Router{
		Resolver: &fakeResolver{targets: []Target{{Kind: TargetA2AGRPC, Endpoint: "grpc://" + addr, InstanceID: "inst-1", Namespace: "team", Agent: "my-agent"}}},
		Bridge:   &A2ABridge{Endpoint: "grpc://" + addr},
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"message":{"messageId":"m1","parts":[{"kind":"text","text":"hi"}]}}}`))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "mockllm-echo: hi") || svc.sends != 4 {
		t.Fatalf("message/send: status %d after %d sends, body %s", rec.Code, svc.sends, rec.Body.String())
	}
	if svc.lastMsg.GetMessageId() != "m1" {
		t.Errorf("the retried send carried message %q, want the client's m1", svc.lastMsg.GetMessageId())
	}

	svc.sends = 0
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":2,"method":"message/stream","params":{"message":{"parts":[{"kind":"text","text":"hi"}]}}}`))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "data: ") || svc.sends != 4 {
		t.Fatalf("message/stream: status %d after %d sends, body %s", rec.Code, svc.sends, rec.Body.String())
	}

	// Past the ready timeout the refusal reaches the client as a 503 to retry.
	svc.sends, svc.notAccepted = 0, 1<<30
	r.ReadyTimeout = 50 * time.Millisecond
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":3,"method":"message/send","params":{"message":{"parts":[{"kind":"text","text":"hi"}]}}}`))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" || svc.sends < 2 {
		t.Fatalf("still refused: status %d after %d sends, body %s", rec.Code, svc.sends, rec.Body.String())
	}
}

func TestBridge_MessageStreamRelaysEventsAsSSE(t *testing.T) {
	svc, addr := startFakeA2A(t)
	svc.answerWithTask = true
	r := &Router{
		Resolver: &fakeResolver{targets: []Target{{Kind: TargetA2AGRPC, Endpoint: "grpc://" + addr, InstanceID: "inst-1", Namespace: "team", Agent: "my-agent"}}},
		Bridge:   &A2ABridge{Endpoint: "grpc://" + addr},
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":9,"method":"message/stream",`+
		`"params":{"message":{"contextId":"ctx-s","parts":[{"kind":"text","text":"hi"}]}}}`))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d content-type %q body %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	var frames []map[string]any
	for line := range strings.SplitSeq(rec.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var f map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &f); err != nil {
			t.Fatalf("frame %q: %v", line, err)
		}
		frames = append(frames, f)
	}
	// working → artifact → artifact(append) → completed(final): four events, the fake's stream.
	if len(frames) != 4 {
		t.Fatalf("frames = %d: %s", len(frames), rec.Body.String())
	}
	for i, f := range frames {
		if f["id"] != float64(9) {
			t.Errorf("frame %d id = %v", i, f["id"])
		}
		if res := f["result"].(map[string]any); res["contextId"] != "ctx-s" {
			t.Errorf("frame %d contextId = %v, want the client's", i, res["contextId"])
		}
	}
	first := frames[0]["result"].(map[string]any)
	if first["kind"] != "status-update" || first["final"] != false {
		t.Errorf("first = %v", first)
	}
	if second := frames[1]["result"].(map[string]any); second["kind"] != "artifact-update" || !strings.Contains(rec.Body.String(), "mockllm-echo: ") {
		t.Errorf("second = %v", second)
	}
	last := frames[3]["result"].(map[string]any)
	if last["kind"] != "status-update" || last["final"] != true || last["status"].(map[string]any)["state"] != "completed" {
		t.Errorf("last = %v", last)
	}
}

// A2A v1 streams carry no `final` flag; kagent 1.0.0-alpha4 ends one with the terminal Task.
// The v0.3 client still gets the final status-update it waits for, after the Task.
func TestBridge_MessageStreamEndingWithATaskGetsAFinalStatusUpdate(t *testing.T) {
	svc, addr := startFakeA2A(t)
	svc.answerWithTask, svc.endWithTask = true, true
	r := &Router{
		Resolver: &fakeResolver{targets: []Target{{Kind: TargetA2AGRPC, Endpoint: "grpc://" + addr, InstanceID: "inst-1", Namespace: "team", Agent: "my-agent"}}},
		Bridge:   &A2ABridge{Endpoint: "grpc://" + addr},
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":9,"method":"message/stream",`+
		`"params":{"message":{"contextId":"ctx-s","parts":[{"kind":"text","text":"hi"}]}}}`))
	var kinds []string
	var last map[string]any
	for line := range strings.SplitSeq(rec.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var f map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &f); err != nil {
			t.Fatalf("frame %q: %v", line, err)
		}
		last = f["result"].(map[string]any)
		kinds = append(kinds, last["kind"].(string))
	}
	if strings.Join(kinds, ",") != "status-update,artifact-update,artifact-update,task,status-update" {
		t.Fatalf("event kinds = %v: %s", kinds, rec.Body.String())
	}
	if last["final"] != true || last["status"].(map[string]any)["state"] != "completed" || last["contextId"] != "ctx-s" {
		t.Errorf("closing event = %v", last)
	}
}

func TestBridge_NoBridgeConfiguredIs502(t *testing.T) {
	r := &Router{Resolver: &fakeResolver{targets: []Target{{Kind: TargetA2AGRPC, Endpoint: "grpc://x:1", InstanceID: "i"}}}}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":1,"method":"message/send","params":{}}`))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "KAGENT_GRPC_ENDPOINT") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

func TestBridge_ArtifactStreamBecomesACompletedTask(t *testing.T) {
	svc, addr := startFakeA2A(t)
	svc.answerWithTask = true
	r := &Router{
		Resolver: &fakeResolver{targets: []Target{{Kind: TargetA2AGRPC, Endpoint: "grpc://" + addr, InstanceID: "inst-1", Namespace: "team", Agent: "my-agent"}}},
		Bridge:   &A2ABridge{Endpoint: "grpc://" + addr},
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, grpcRequest(`{"jsonrpc":"2.0","id":3,"method":"message/send",`+
		`"params":{"message":{"contextId":"ctx-a","parts":[{"kind":"text","text":"hi"}]}}}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`"kind":"task"`, `"id":"agentidp:my-agent-session-abc123:task-1"`, `"state":"completed"`, `mockllm-echo: hi`, `"contextId":"ctx-a"`, `"artifacts"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %s: %s", want, body)
		}
	}
	var resp struct {
		Result struct {
			Status struct {
				Message struct{ Role string } `json:"message"`
			} `json:"status"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Result.Status.Message.Role != "agent" {
		t.Errorf("status.message should be the last agent reply: %v %s", err, body)
	}
}

func TestBridge_SendsTheSessionKeyAsBearer(t *testing.T) {
	svc, addr := startFakeA2A(t)
	body := `{"jsonrpc":"2.0","id":"1","method":"message/send",` +
		`"params":{"message":{"role":"user","messageId":"m1","contextId":"ctx-a","parts":[{"kind":"text","text":"hi"}]}}}`

	r := &Router{
		Resolver: &fakeResolver{targets: []Target{{Kind: TargetA2AGRPC, Endpoint: "grpc://" + addr, InstanceID: "inst-1", BearerToken: "sk-session-key"}}},
		Bridge:   &A2ABridge{Endpoint: "grpc://" + addr},
	}
	req := grpcRequest(body)
	req.Header.Set("Authorization", "Bearer client-token")
	r.ServeHTTP(httptest.NewRecorder(), req)
	if got := svc.lastMD.Get("authorization"); len(got) != 1 || got[0] != "Bearer sk-session-key" {
		t.Errorf("the session's own key wins over the client's header: authorization = %v", got)
	}

	r.Resolver = &fakeResolver{targets: []Target{{Kind: TargetA2AGRPC, Endpoint: "grpc://" + addr, InstanceID: "inst-1"}}}
	req = grpcRequest(body)
	req.Header.Set("Authorization", "Bearer client-token")
	r.ServeHTTP(httptest.NewRecorder(), req)
	if got := svc.lastMD.Get("authorization"); len(got) != 0 {
		t.Errorf("a caller's credential is the gateway's and never reaches kagent: %v", got)
	}
}
