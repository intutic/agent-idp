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
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocmodev3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/grpc/metadata"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails"
)

// fakeStream implements extprocv3.ExternalProcessor_ProcessServer in-memory, for testing
// Server.Process without a real gRPC connection.
type fakeStream struct {
	recvQueue []*extprocv3.ProcessingRequest
	recvIdx   int
	sent      []*extprocv3.ProcessingResponse
}

func (f *fakeStream) Recv() (*extprocv3.ProcessingRequest, error) {
	if f.recvIdx >= len(f.recvQueue) {
		return nil, io.EOF
	}
	req := f.recvQueue[f.recvIdx]
	f.recvIdx++
	return req, nil
}

func (f *fakeStream) Send(resp *extprocv3.ProcessingResponse) error {
	f.sent = append(f.sent, resp)
	return nil
}

func (f *fakeStream) Context() context.Context     { return context.Background() }
func (f *fakeStream) SetHeader(metadata.MD) error  { return nil }
func (f *fakeStream) SendHeader(metadata.MD) error { return nil }
func (f *fakeStream) SetTrailer(metadata.MD)       {}
func (f *fakeStream) SendMsg(m any) error          { return nil }
func (f *fakeStream) RecvMsg(m any) error          { return nil }

func headersRequest(path string) *extprocv3.ProcessingRequest {
	return &extprocv3.ProcessingRequest{
		Request: &extprocv3.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extprocv3.HttpHeaders{
				Headers: &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":path", Value: path}}},
			},
		},
	}
}

func bodyRequest(body string) *extprocv3.ProcessingRequest {
	return &extprocv3.ProcessingRequest{
		Request: &extprocv3.ProcessingRequest_RequestBody{RequestBody: &extprocv3.HttpBody{Body: []byte(body)}},
	}
}

// fakeResolver implements PolicyResolver directly from a fixed answer.
type fakeResolver struct {
	provider guardrails.Provider
	cfg      guardrails.GuardrailConfig
	ok       bool
	err      error
}

func (f *fakeResolver) Resolve(_ context.Context, _, _ string) (guardrails.Provider, guardrails.GuardrailConfig, bool, error) {
	return f.provider, f.cfg, f.ok, f.err
}

// fakeProvider implements guardrails.Provider with a fixed Evaluate result, for testing
// Server's verdict-to-response mapping without a real intuticshim/presidio/nemo provider.
type fakeProvider struct {
	verdict guardrails.Verdict
	err     error
}

var _ guardrails.Provider = fakeProvider{}

func (fakeProvider) Name() string { return "fake" }
func (fakeProvider) RenderSidecar(_ platformv1beta1.GuardrailPolicy) corev1.Container {
	return corev1.Container{}
}
func (fakeProvider) MapPolicy(_ platformv1beta1.GuardrailPolicy) (guardrails.GuardrailConfig, error) {
	return guardrails.GuardrailConfig{}, nil
}
func (p fakeProvider) Evaluate(_ context.Context, _ guardrails.Direction, _ []byte, _ guardrails.GuardrailConfig) (guardrails.Verdict, error) {
	return p.verdict, p.err
}
func (fakeProvider) ProgramEgress(_ context.Context, _ *platformv1beta1.ManagedAgent) error {
	return nil
}
func (fakeProvider) Health() metav1.ConditionStatus { return metav1.ConditionTrue }

func TestServer_Process_AllowsWhenNoAgentPath(t *testing.T) {
	s := &Server{Resolver: &fakeResolver{ok: true, provider: fakeProvider{verdict: guardrails.Verdict{Action: guardrails.ActionHijack}}}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/mcp/default/some-tool"),
		bodyRequest(`{"jsonrpc":"2.0"}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(stream.sent) != 2 {
		t.Fatalf("sent %d responses, want 2", len(stream.sent))
	}
	// A non-agent path must never be blocked, even though the fake resolver would say
	// HIJACK — because parseAgentPath already gated it out before Resolve is ever called.
	if _, ok := stream.sent[1].Response.(*extprocv3.ProcessingResponse_ImmediateResponse); ok {
		t.Error("non-agent-path body was blocked, want passthrough")
	}
}

func TestServer_Process_AllowsOnBypass(t *testing.T) {
	s := &Server{Resolver: &fakeResolver{ok: true, provider: fakeProvider{verdict: guardrails.Verdict{Action: guardrails.ActionBypass}}}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{"jsonrpc":"2.0"}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	bodyResp, ok := stream.sent[1].Response.(*extprocv3.ProcessingResponse_RequestBody)
	if !ok {
		t.Fatalf("response = %T, want RequestBody", stream.sent[1].Response)
	}
	if bodyResp.RequestBody.Response != nil {
		t.Error("BYPASS must not carry a body mutation")
	}
}

func TestServer_Process_ReplacesBodyOnEnhance(t *testing.T) {
	redacted := []byte(`{"jsonrpc":"2.0","redacted":true}`)
	s := &Server{Resolver: &fakeResolver{ok: true, provider: fakeProvider{verdict: guardrails.Verdict{Action: guardrails.ActionEnhance, Payload: redacted}}}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{"jsonrpc":"2.0","secret":"AKIA..."}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	bodyResp := stream.sent[1].Response.(*extprocv3.ProcessingResponse_RequestBody)
	if bodyResp.RequestBody.Response == nil || bodyResp.RequestBody.Response.Status != extprocv3.CommonResponse_CONTINUE_AND_REPLACE {
		t.Fatalf("response = %+v, want CONTINUE_AND_REPLACE", bodyResp.RequestBody.Response)
	}
	mutation := bodyResp.RequestBody.Response.BodyMutation.Mutation.(*extprocv3.BodyMutation_Body)
	if string(mutation.Body) != string(redacted) {
		t.Errorf("mutated body = %q, want %q", mutation.Body, redacted)
	}
}

// Found live (Aug 2026): agentgateway rejects a request_body mutation with "content-length
// mismatch" unless content-length is explicitly overwritten to the new body's length — the
// original request's header still reflects the pre-redaction size otherwise.
func TestServer_Process_SetsContentLengthOnEnhance(t *testing.T) {
	redacted := []byte(`{"jsonrpc":"2.0","redacted":true}`)
	s := &Server{Resolver: &fakeResolver{ok: true, provider: fakeProvider{verdict: guardrails.Verdict{Action: guardrails.ActionEnhance, Payload: redacted}}}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{"jsonrpc":"2.0","secret":"AKIA... a much longer original body"}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	bodyResp := stream.sent[1].Response.(*extprocv3.ProcessingResponse_RequestBody)
	if bodyResp.RequestBody.Response == nil || bodyResp.RequestBody.Response.HeaderMutation == nil {
		t.Fatalf("response = %+v, want a HeaderMutation setting content-length", bodyResp.RequestBody.Response)
	}
	set := bodyResp.RequestBody.Response.HeaderMutation.SetHeaders
	if len(set) != 1 || set[0].Header.Key != "content-length" || set[0].Header.Value != strconv.Itoa(len(redacted)) {
		t.Errorf("SetHeaders = %+v, want [content-length=%d]", set, len(redacted))
	}
}

func TestServer_Process_BlocksOnHijack(t *testing.T) {
	s := &Server{Resolver: &fakeResolver{ok: true, provider: fakeProvider{verdict: guardrails.Verdict{
		Action: guardrails.ActionHijack, Reason: "secret detected"}}}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{"jsonrpc":"2.0","secret":"AKIA..."}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	immediate, ok := stream.sent[1].Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
	if !ok {
		t.Fatalf("response = %T, want ImmediateResponse", stream.sent[1].Response)
	}
	if immediate.ImmediateResponse.Status.Code != 403 {
		t.Errorf("status code = %v, want 403", immediate.ImmediateResponse.Status.Code)
	}
	if string(immediate.ImmediateResponse.Body) != "secret detected" {
		t.Errorf("body = %q, want the verdict reason", immediate.ImmediateResponse.Body)
	}
}

func TestServer_Process_BlocksOnHold(t *testing.T) {
	s := &Server{Resolver: &fakeResolver{ok: true, provider: fakeProvider{verdict: guardrails.Verdict{
		Action: guardrails.ActionHold, Reason: "held pending approval"}}}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if _, ok := stream.sent[1].Response.(*extprocv3.ProcessingResponse_ImmediateResponse); !ok {
		t.Fatalf("response = %T, want ImmediateResponse — HOLD must never fall through to allow", stream.sent[1].Response)
	}
}

// guardianResolver is a fakeResolver whose agents' guardians hold their own model calls.
type guardianResolver struct {
	fakeResolver
	holds bool
}

func (g *guardianResolver) GuardianHolds(context.Context, string, string) bool { return g.holds }

func TestServer_Process_DefersHoldToTheGuardian(t *testing.T) {
	for _, holds := range []bool{true, false} {
		s := &Server{Resolver: &guardianResolver{holds: holds, fakeResolver: fakeResolver{ok: true, provider: fakeProvider{verdict: guardrails.Verdict{
			Action: guardrails.ActionHold, Rule: "dlp.gitlab-token", Reason: "held pending approval"}}}}}
		stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
			headersRequest("/a2a/default/my-agent/"),
			bodyRequest(`{}`),
		}}
		if err := s.Process(stream); err != nil {
			t.Fatalf("Process: %v", err)
		}
		_, blocked := stream.sent[1].Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
		if blocked == holds {
			t.Errorf("guardian holds=%v: blocked=%v — a hold goes to the guardian when it enforces the call, and is the gateway's otherwise", holds, blocked)
		}
	}
}

func TestServer_Process_DefersAReplysHoldToTheGuardian(t *testing.T) {
	for _, holds := range []bool{true, false} {
		res := &guardianResolver{holds: holds, fakeResolver: fakeResolver{ok: true, provider: fakeProvider{verdict: guardrails.Verdict{
			Action: guardrails.ActionHold, Rule: "dlp.gitlab-token", Reason: "secret pattern detected"}}}}
		s := &Server{Resolver: res}
		state := &streamState{namespace: "default", name: "my-agent"}
		resp := s.handleResponseBody(context.Background(), state, []byte(`{"jsonrpc":"2.0","id":"1","result":{"kind":"task"}}`))
		body := resp.GetResponseBody().GetResponse().GetBodyMutation().GetBody()
		blocked := strings.Contains(string(body), "response blocked")
		if blocked == holds {
			t.Errorf("guardian holds=%v: reply blocked=%v (body %q)", holds, blocked, body)
		}
	}
}

func TestServer_Process_FailsOpenWhenResolverErrors(t *testing.T) {
	s := &Server{Resolver: &fakeResolver{err: errors.New("boom")}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if _, ok := stream.sent[1].Response.(*extprocv3.ProcessingResponse_ImmediateResponse); ok {
		t.Error("a resolver error must fail OPEN (allow), not block — see this package's doc")
	}
}

func TestServer_Process_FailsOpenWhenNotOK(t *testing.T) {
	s := &Server{Resolver: &fakeResolver{ok: false}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if _, ok := stream.sent[1].Response.(*extprocv3.ProcessingResponse_ImmediateResponse); ok {
		t.Error("guardrails not requested/configured must allow, not block")
	}
}

func TestServer_Process_FailsOpenWhenEvaluateErrors(t *testing.T) {
	s := &Server{Resolver: &fakeResolver{ok: true, provider: fakeProvider{err: errors.New("presidio unreachable")}}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if _, ok := stream.sent[1].Response.(*extprocv3.ProcessingResponse_ImmediateResponse); ok {
		t.Error("an Evaluate error must fail open, not block")
	}
}

func TestServer_Process_PassthroughForResponsePhases(t *testing.T) {
	s := &Server{}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		{Request: &extprocv3.ProcessingRequest_ResponseHeaders{ResponseHeaders: &extprocv3.HttpHeaders{}}},
		{Request: &extprocv3.ProcessingRequest_ResponseBody{ResponseBody: &extprocv3.HttpBody{}}},
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if _, ok := stream.sent[0].Response.(*extprocv3.ProcessingResponse_ResponseHeaders); !ok {
		t.Errorf("response[0] = %T, want ResponseHeaders", stream.sent[0].Response)
	}
	if _, ok := stream.sent[1].Response.(*extprocv3.ProcessingResponse_ResponseBody); !ok {
		t.Errorf("response[1] = %T, want ResponseBody", stream.sent[1].Response)
	}
}

// fakeSessionBroker implements SessionBroker directly from a fixed answer.
type fakeSessionBroker struct {
	name string
	err  error
	// calls records every (namespace, agentName, contextID) EnsureSession was invoked
	// with, so tests can assert on the exact contextID the server resolved/generated.
	calls [][3]string
	// callers records the caller of every EnsureSession and CheckCaller call.
	callers []Caller
	// checkErr is CheckCaller's answer.
	checkErr error
}

func (f *fakeSessionBroker) EnsureSession(_ context.Context, namespace, agentName, contextID string, caller Caller) (string, error) {
	f.calls = append(f.calls, [3]string{namespace, agentName, contextID})
	f.callers = append(f.callers, caller)
	return f.name, f.err
}

func (f *fakeSessionBroker) CheckCaller(_ context.Context, _, _ string, caller Caller) error {
	f.callers = append(f.callers, caller)
	return f.checkErr
}

func TestServer_Process_SessionHeaderSetOnAllow(t *testing.T) {
	broker := &fakeSessionBroker{name: "my-agent-session-abc123"}
	s := &Server{Sessions: broker, Resolver: &fakeResolver{ok: false}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{"jsonrpc":"2.0","method":"message/send","params":{"message":{"contextId":"conv-1","parts":[]}}}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	bodyResp := stream.sent[1].Response.(*extprocv3.ProcessingResponse_RequestBody)
	if bodyResp.RequestBody.Response == nil || bodyResp.RequestBody.Response.HeaderMutation == nil {
		t.Fatalf("response = %+v, want a HeaderMutation setting %s", bodyResp.RequestBody.Response, SessionHeader)
	}
	set := bodyResp.RequestBody.Response.HeaderMutation.SetHeaders
	if len(set) != 2 || set[0].Header.Key != SessionHeader || set[0].Header.Value != "my-agent-session-abc123" {
		t.Errorf("SetHeaders = %+v", set)
	}
	// M5b: the agent identity travels with the session so the session router can resolve it.
	if set[1].Header.Key != AgentHeader || set[1].Header.Value != "default/my-agent" {
		t.Errorf("SetHeaders[1] = %+v, want %s=default/my-agent", set[1], AgentHeader)
	}
	if len(broker.calls) != 1 || broker.calls[0] != [3]string{"default", "my-agent", "conv-1"} {
		t.Errorf("EnsureSession calls = %v, want [[default my-agent conv-1]]", broker.calls)
	}
}

func TestServer_Process_ScopedTaskCallFindsItsSession(t *testing.T) {
	broker := &fakeSessionBroker{name: "unused"}
	s := &Server{Sessions: broker, Resolver: &fakeResolver{ok: false}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{"jsonrpc":"2.0","id":1,"method":"GetTask","params":{"id":"agentidp:my-agent-session-7:t-1"}}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	set := stream.sent[1].Response.(*extprocv3.ProcessingResponse_RequestBody).RequestBody.Response.HeaderMutation.SetHeaders
	if len(set) != 2 || set[0].Header.Value != "my-agent-session-7" || set[1].Header.Value != "default/my-agent" {
		t.Errorf("SetHeaders = %+v, want the session the task id names and the agent", set)
	}
	if len(broker.calls) != 0 {
		t.Errorf("a task call minted a session: %v", broker.calls)
	}
}

func TestServer_Process_NoSessionHeaderWhenNotConfigured(t *testing.T) {
	s := &Server{Resolver: &fakeResolver{ok: false}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{"jsonrpc":"2.0","method":"message/send","params":{"message":{"contextId":"conv-1","parts":[]}}}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	bodyResp := stream.sent[1].Response.(*extprocv3.ProcessingResponse_RequestBody)
	if bodyResp.RequestBody.Response != nil {
		t.Errorf("response = %+v, want a plain CONTINUE with no Sessions broker configured", bodyResp.RequestBody.Response)
	}
}

func TestServer_Process_GeneratesAndInjectsContextIDWhenAbsent(t *testing.T) {
	broker := &fakeSessionBroker{name: "my-agent-session-xyz"}
	s := &Server{Sessions: broker}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{"jsonrpc":"2.0","method":"message/send","params":{"message":{"parts":[]}}}`), // no contextId
		{Request: &extprocv3.ProcessingRequest_ResponseBody{ResponseBody: &extprocv3.HttpBody{
			Body: []byte(`{"jsonrpc":"2.0","result":{"kind":"message","messageId":"abc"}}`),
		}}},
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(broker.calls) != 1 {
		t.Fatalf("EnsureSession calls = %d, want 1", len(broker.calls))
	}
	generatedID := broker.calls[0][2]
	if generatedID == "" {
		t.Fatal("EnsureSession was called with an empty contextID, want a server-generated one")
	}

	respBody := stream.sent[2].Response.(*extprocv3.ProcessingResponse_ResponseBody)
	if respBody.ResponseBody.Response == nil {
		t.Fatal("response_body was passed through unmodified, want the generated contextId injected")
	}
	mutation := respBody.ResponseBody.Response.BodyMutation.Mutation.(*extprocv3.BodyMutation_Body)
	var envelope map[string]any
	if err := json.Unmarshal(mutation.Body, &envelope); err != nil {
		t.Fatalf("mutated response body isn't valid JSON: %v", err)
	}
	result := envelope["result"].(map[string]any)
	if result["contextId"] != generatedID {
		t.Errorf("injected contextId = %v, want the same one EnsureSession was called with (%q)", result["contextId"], generatedID)
	}
}

func TestServer_Process_NoResponseMutationWhenClientSuppliedContextID(t *testing.T) {
	broker := &fakeSessionBroker{name: "my-agent-session-xyz"}
	s := &Server{Sessions: broker}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{"jsonrpc":"2.0","method":"message/send","params":{"message":{"contextId":"conv-1","parts":[]}}}`),
		{Request: &extprocv3.ProcessingRequest_ResponseBody{ResponseBody: &extprocv3.HttpBody{
			Body: []byte(`{"jsonrpc":"2.0","result":{"kind":"message"}}`),
		}}},
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	respBody := stream.sent[2].Response.(*extprocv3.ProcessingResponse_ResponseBody)
	if respBody.ResponseBody.Response != nil {
		t.Error("response was mutated, want passthrough — the client already supplied a contextId")
	}
}

// Found live (Aug 2026) against a real kagent Declarative agent: its ADK backend mints its
// OWN contextId into the response regardless of the request — a genuinely different
// upstream behavior from harness-echo/harness-chat, which only ever carry whatever
// this hook injects. This pins the fix: the session must be re-minted under the upstream's
// real ID (what the client actually sees and will echo back), not left keyed under this
// hook's own guess.
func TestServer_Process_ReconcilesSessionToUpstreamGeneratedContextID(t *testing.T) {
	broker := &fakeSessionBroker{name: "coding-helper-session-guess"}
	s := &Server{Sessions: broker}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/coding-helper/"),
		bodyRequest(`{"jsonrpc":"2.0","method":"message/send","params":{"message":{"parts":[]}}}`), // no contextId
		{Request: &extprocv3.ProcessingRequest_ResponseBody{ResponseBody: &extprocv3.HttpBody{
			// kagent's ADK stamps its own contextId, independent of the request.
			Body: []byte(`{"jsonrpc":"2.0","result":{"kind":"task","contextId":"kagent-adk-own-id"}}`),
		}}},
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(broker.calls) != 2 {
		t.Fatalf("EnsureSession calls = %d, want 2 (request-time guess + response-time reconcile)", len(broker.calls))
	}
	guessedID := broker.calls[0][2]
	reconciledID := broker.calls[1][2]
	if guessedID == "kagent-adk-own-id" {
		t.Fatal("request-time guess coincidentally matched the upstream ID — test setup is not exercising the mismatch")
	}
	if reconciledID != "kagent-adk-own-id" {
		t.Errorf("second EnsureSession call used contextID = %q, want the upstream's real ID %q", reconciledID, "kagent-adk-own-id")
	}

	// The response is never mutated in this case — the upstream already carries its own
	// valid contextId, so injectContextID's own no-op-when-present rule still applies.
	respBody := stream.sent[2].Response.(*extprocv3.ProcessingResponse_ResponseBody)
	if respBody.ResponseBody.Response != nil {
		t.Error("response was mutated, want passthrough — the upstream already supplied its own contextId")
	}
}

func TestServer_Process_SessionMintFailureDoesNotBlock(t *testing.T) {
	broker := &fakeSessionBroker{err: errors.New("apiserver unreachable")}
	s := &Server{Sessions: broker, Resolver: &fakeResolver{ok: false}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{"jsonrpc":"2.0","method":"message/send","params":{"message":{"contextId":"conv-1","parts":[]}}}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if _, ok := stream.sent[1].Response.(*extprocv3.ProcessingResponse_ImmediateResponse); ok {
		t.Error("a session-minting failure must fail open, not block")
	}
}

func TestParseAgentPath(t *testing.T) {
	tests := []struct {
		path     string
		wantNS   string
		wantName string
		wantOK   bool
	}{
		{"/a2a/default/my-agent/", "default", "my-agent", true},
		{"/a2a/default/my-agent/.well-known/agent-card.json", "default", "my-agent", true},
		{"/a2a/default/my-agent", "default", "my-agent", true},
		{"/mcp/default/some-tool", "", "", false},
		{"/", "", "", false},
		{"/a2a/default", "", "", false},
		{"/a2a//my-agent", "", "", false},
	}
	for _, tt := range tests {
		ns, name, ok := parseAgentPath(tt.path)
		if ok != tt.wantOK || ns != tt.wantNS || name != tt.wantName {
			t.Errorf("parseAgentPath(%q) = (%q, %q, %v), want (%q, %q, %v)", tt.path, ns, name, ok, tt.wantNS, tt.wantName, tt.wantOK)
		}
	}
}

// dirProvider answers a different verdict per direction, so a test can leave the request
// alone and act on the reply.
type dirProvider struct {
	fakeProvider
	byDir map[guardrails.Direction]guardrails.Verdict
}

func (p dirProvider) Evaluate(_ context.Context, dir guardrails.Direction, _ []byte, _ guardrails.GuardrailConfig) (guardrails.Verdict, error) {
	return p.byDir[dir], nil
}

func headersRequestWith(path string, kv ...string) *extprocv3.ProcessingRequest {
	req := headersRequest(path)
	h := req.Request.(*extprocv3.ProcessingRequest_RequestHeaders).RequestHeaders.Headers
	for i := 0; i+1 < len(kv); i += 2 {
		h.Headers = append(h.Headers, &corev3.HeaderValue{Key: kv[i], Value: kv[i+1]})
	}
	return req
}

func responseBodyRequest(body string) *extprocv3.ProcessingRequest {
	return &extprocv3.ProcessingRequest{
		Request: &extprocv3.ProcessingRequest_ResponseBody{ResponseBody: &extprocv3.HttpBody{Body: []byte(body)}},
	}
}

func TestServer_Process_AsksForABufferedReplyUnlessTheClientStreams(t *testing.T) {
	s := &Server{}
	cases := []struct {
		name string
		req  *extprocv3.ProcessingRequest
		want bool
	}{
		{"POST message/send", headersRequestWith("/a2a/default/my-agent/", ":method", "POST", "accept", "application/json"), true},
		{"POST without an Accept header", headersRequestWith("/a2a/default/my-agent/", ":method", "POST"), true},
		{"POST message/stream client", headersRequestWith("/a2a/default/my-agent/", ":method", "POST", "accept", "text/event-stream"), false},
		{"GET card", headersRequestWith("/a2a/default/my-agent/.well-known/agent-card.json", ":method", "GET"), false},
		{"not an agent path", headersRequestWith("/mcp/tools", ":method", "POST"), false},
	}
	for _, tc := range cases {
		stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{tc.req}}
		if err := s.Process(stream); err != nil {
			t.Fatalf("%s: Process: %v", tc.name, err)
		}
		got := stream.sent[0].ModeOverride != nil && stream.sent[0].ModeOverride.ResponseBodyMode == extprocmodev3.ProcessingMode_BUFFERED
		if got != tc.want {
			t.Errorf("%s: buffered response override = %v, want %v", tc.name, got, tc.want)
		}
		if got && stream.sent[0].ModeOverride.RequestBodyMode != extprocmodev3.ProcessingMode_BUFFERED {
			t.Errorf("%s: the override must keep the request body phase on (NONE is the zero value)", tc.name)
		}
	}
}

func TestServer_Process_ScansTheReply(t *testing.T) {
	redacted := []byte(`{"jsonrpc":"2.0","id":"7","result":{"kind":"message","parts":[{"kind":"text","text":"[REDACTED]"}]}}`)
	s := &Server{Resolver: &fakeResolver{ok: true, provider: dirProvider{byDir: map[guardrails.Direction]guardrails.Verdict{
		guardrails.DirectionRequest:  {Action: guardrails.ActionBypass},
		guardrails.DirectionResponse: {Action: guardrails.ActionEnhance, Payload: redacted},
	}}}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequestWith("/a2a/default/my-agent/", ":method", "POST"),
		bodyRequest(`{"jsonrpc":"2.0","id":"7","method":"message/send","params":{"message":{"contextId":"c1"}}}`),
		responseBodyRequest(`{"jsonrpc":"2.0","id":"7","result":{"kind":"message","parts":[{"kind":"text","text":"sk-SECRET"}]}}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	reqBody := stream.sent[1].Response.(*extprocv3.ProcessingResponse_RequestBody).RequestBody
	if reqBody.Response != nil && reqBody.Response.BodyMutation != nil {
		t.Errorf("the request was BYPASS and must not be rewritten")
	}
	resp := stream.sent[2].Response.(*extprocv3.ProcessingResponse_ResponseBody).ResponseBody
	if resp.Response == nil || resp.Response.Status != extprocv3.CommonResponse_CONTINUE_AND_REPLACE {
		t.Fatalf("response body phase must replace the reply on ENHANCE: %+v", resp)
	}
	if got := resp.Response.BodyMutation.Mutation.(*extprocv3.BodyMutation_Body).Body; string(got) != string(redacted) {
		t.Errorf("reply = %s, want the redacted payload", got)
	}
}

func TestServer_Process_BlocksTheReplyWithAJSONRPCError(t *testing.T) {
	s := &Server{Resolver: &fakeResolver{ok: true, provider: dirProvider{byDir: map[guardrails.Direction]guardrails.Verdict{
		guardrails.DirectionRequest:  {Action: guardrails.ActionBypass},
		guardrails.DirectionResponse: {Action: guardrails.ActionHijack, Rule: "dlp.secret", Reason: "secret detected in the reply"},
	}}}}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequestWith("/a2a/default/my-agent/", ":method", "POST"),
		bodyRequest(`{"jsonrpc":"2.0","id":42,"method":"message/send","params":{"message":{"contextId":"c1"}}}`),
		responseBodyRequest(`{"jsonrpc":"2.0","id":42,"result":{"kind":"message","parts":[{"kind":"text","text":"sk-SECRET"}]}}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	resp := stream.sent[2].Response.(*extprocv3.ProcessingResponse_ResponseBody).ResponseBody
	got := string(resp.Response.BodyMutation.Mutation.(*extprocv3.BodyMutation_Body).Body)
	if !strings.Contains(got, `"id":42`) || !strings.Contains(got, `"code":-32000`) || !strings.Contains(got, "secret detected in the reply") {
		t.Errorf("blocked reply must be a JSON-RPC error keeping the id: %s", got)
	}
	if strings.Contains(got, "sk-SECRET") {
		t.Errorf("the blocked reply must not leak the original text: %s", got)
	}
}

// fakeWaker answers Wake from a fixed set of hibernated agents and records the asks.
type fakeWaker struct {
	hibernated map[string]bool
	asked      []string
}

func (f *fakeWaker) Wake(_ context.Context, namespace, name string) bool {
	f.asked = append(f.asked, namespace+"/"+name)
	return f.hibernated[namespace+"/"+name]
}

func TestServer_Process_AnswersResumingForAHibernatedAgent(t *testing.T) {
	waker := &fakeWaker{hibernated: map[string]bool{"default/sleepy": true}}
	s := &Server{Resolver: &fakeResolver{ok: false}, Wake: waker}

	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequestWith("/a2a/default/sleepy/", ":method", "POST"),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	imm, ok := stream.sent[0].Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
	if !ok {
		t.Fatalf("want an immediate response for a hibernated agent, got %T", stream.sent[0].Response)
	}
	if imm.ImmediateResponse.Status.Code != typev3.StatusCode_ServiceUnavailable {
		t.Errorf("status = %v, want 503", imm.ImmediateResponse.Status.Code)
	}
	var retryAfter string
	for _, h := range imm.ImmediateResponse.Headers.SetHeaders {
		if h.Header.Key == "retry-after" {
			retryAfter = string(h.Header.RawValue)
		}
	}
	if retryAfter == "" {
		t.Error("want a Retry-After header on the resuming answer")
	}
	if !strings.Contains(string(imm.ImmediateResponse.Body), "resuming") {
		t.Errorf("body = %s, want a JSON-RPC error naming the resume", imm.ImmediateResponse.Body)
	}

	// A GET (the agent card), an awake agent and a non-agent path all pass through.
	for _, req := range []*extprocv3.ProcessingRequest{
		headersRequestWith("/a2a/default/sleepy/.well-known/agent-card.json", ":method", "GET"),
		headersRequestWith("/a2a/default/awake/", ":method", "POST"),
		headersRequestWith("/mcp/default/some-tool", ":method", "POST"),
	} {
		stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{req}}
		if err := s.Process(stream); err != nil {
			t.Fatalf("Process: %v", err)
		}
		if _, ok := stream.sent[0].Response.(*extprocv3.ProcessingResponse_ImmediateResponse); ok {
			t.Errorf("%s was answered immediately, want passthrough", headerValue(req.GetRequestHeaders(), ":path"))
		}
	}
	if len(waker.asked) != 2 {
		t.Errorf("Wake asked %v, want only the two agent POSTs", waker.asked)
	}
}
