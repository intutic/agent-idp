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
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/intutic/agent-idp/pkg/metering/decisionlog"
)

var alice = Caller{Issuer: "https://kubernetes.default.svc.cluster.local", Subject: "system:serviceaccount:team:alice"}

// withCaller stamps the metadataContext agentgateway sends once it validated caller's JWT.
func withCaller(req *extprocv3.ProcessingRequest, c Caller) *extprocv3.ProcessingRequest {
	fields, _ := structpb.NewStruct(map[string]any{"issuer": c.Issuer, "subject": c.Subject})
	req.MetadataContext = &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{MetadataNamespace: fields}}
	return req
}

func TestServer_Process_PassesTheVerifiedCallerToTheBroker(t *testing.T) {
	broker := &fakeSessionBroker{name: "helper-session-1"}
	s := &Server{Sessions: broker}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		withCaller(headersRequest("/a2a/team/helper/"), alice),
		bodyRequest(`{"jsonrpc":"2.0","method":"SendMessage","params":{"message":{"contextId":"conv-1","parts":[]}}}`),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(broker.callers, []Caller{alice}) {
		t.Errorf("broker saw callers %v, want the verified one", broker.callers)
	}
}

func TestServer_Process_RefusesAnotherCallersConversation(t *testing.T) {
	var mu sync.Mutex
	var logged []decisionlog.Event
	ingest := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var batch []decisionlog.Event
		_ = json.NewDecoder(r.Body).Decode(&batch)
		mu.Lock()
		logged = append(logged, batch...)
		mu.Unlock()
	}))
	defer ingest.Close()

	for name, tc := range map[string]struct {
		body   string
		broker *fakeSessionBroker
	}{
		"a send": {`{"jsonrpc":"2.0","method":"message/send","params":{"message":{"contextId":"conv-1","parts":[]}}}`,
			&fakeSessionBroker{err: ErrOtherCaller}},
		"a task call": {`{"jsonrpc":"2.0","method":"GetTask","params":{"id":"agentidp:helper-session-1:t1"}}`,
			&fakeSessionBroker{checkErr: ErrOtherCaller}},
	} {
		sink := decisionlog.NewSink(ingest.URL)
		s := &Server{Sessions: tc.broker, Decisions: sink}
		stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
			withCaller(headersRequest("/a2a/team/helper/"), alice), bodyRequest(tc.body),
		}}
		if err := s.Process(stream); err != nil {
			t.Fatal(err)
		}
		sink.Close()
		imm, ok := stream.sent[1].Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
		if !ok || imm.ImmediateResponse.Status.Code != typev3.StatusCode_Forbidden ||
			!strings.Contains(string(imm.ImmediateResponse.Body), "belongs to another caller") {
			t.Errorf("%s: response = %+v, want 403 saying why", name, stream.sent[1].Response)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(logged) != 2 || logged[0].Verdict != VerdictCallerRefused || logged[0].Caller != alice.String() {
		t.Errorf("decisions = %+v, want each refusal logged with the caller", logged)
	}
}

func TestServer_Process_StripsAuthorizationOnAgentPaths(t *testing.T) {
	s := &Server{}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequestWith("/a2a/team/helper/", ":method", "POST", "authorization", "Bearer leaked"),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatal(err)
	}
	headers := stream.sent[0].Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders
	if headers.Response == nil || !slices.Contains(headers.Response.HeaderMutation.GetRemoveHeaders(), "authorization") {
		t.Errorf("response = %+v, want Authorization removed before the agent", headers)
	}

	tools := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{headersRequestWith("/mcp/team/search/", "authorization", "Bearer tool-token")}}
	if err := s.Process(tools); err != nil {
		t.Fatal(err)
	}
	if got := tools.sent[0].Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response; got != nil {
		t.Errorf("a tool route keeps its tool's bearer; response = %+v", got)
	}
}
