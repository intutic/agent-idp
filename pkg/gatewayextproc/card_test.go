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
	"errors"
	"testing"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
)

type fakeCards struct {
	doc       []byte
	ok        bool
	err       error
	requested string
}

func (f *fakeCards) Card(_ context.Context, namespace, name string) ([]byte, bool, error) {
	f.requested = namespace + "/" + name
	return f.doc, f.ok, f.err
}

func cardHeaders(method, path string) *extprocv3.ProcessingRequest {
	return &extprocv3.ProcessingRequest{
		Request: &extprocv3.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extprocv3.HttpHeaders{Headers: &corev3.HeaderMap{Headers: []*corev3.HeaderValue{
				{Key: ":method", Value: method}, {Key: ":path", Value: path},
			}}},
		},
	}
}

func TestIsCardRequest(t *testing.T) {
	cases := map[string]struct {
		method, path string
		want         bool
	}{
		"current name":            {"GET", "/a2a/team-a/planner/.well-known/agent-card.json", true},
		"legacy name":             {"GET", "/a2a/team-a/planner/.well-known/agent.json", true},
		"query string":            {"GET", "/a2a/team-a/planner/.well-known/agent-card.json?x=1", true},
		"POST":                    {"POST", "/a2a/team-a/planner/.well-known/agent-card.json", false},
		"nested deeper":           {"GET", "/a2a/team-a/planner/sub/.well-known/agent-card.json", false},
		"not an agent path":       {"GET", "/mcp/team-a/tool/.well-known/agent-card.json", false},
		"agent JSON-RPC endpoint": {"GET", "/a2a/team-a/planner/", false},
	}
	for name, tc := range cases {
		if got := isCardRequest(tc.method, tc.path); got != tc.want {
			t.Errorf("%s: isCardRequest(%q, %q) = %v, want %v", name, tc.method, tc.path, got, tc.want)
		}
	}
}

func TestServer_Process_ServesAgentCard(t *testing.T) {
	cards := &fakeCards{doc: []byte(`{"name":"planner"}`), ok: true}
	s := &Server{Cards: cards}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		cardHeaders("GET", "/a2a/team-a/planner/.well-known/agent-card.json"),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	imm, ok := stream.sent[0].Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
	if !ok {
		t.Fatalf("response = %T, want an immediate response", stream.sent[0].Response)
	}
	if imm.ImmediateResponse.Status.Code != typev3.StatusCode_OK || string(imm.ImmediateResponse.Body) != `{"name":"planner"}` {
		t.Errorf("immediate response = %d %q", imm.ImmediateResponse.Status.Code, imm.ImmediateResponse.Body)
	}
	if cards.requested != "team-a/planner" {
		t.Errorf("card requested for %q", cards.requested)
	}
}

func TestServer_Process_CardFallsThrough(t *testing.T) {
	for name, cards := range map[string]*fakeCards{
		"no card yet":  {ok: false},
		"lookup error": {err: errors.New("apiserver down")},
	} {
		s := &Server{Cards: cards}
		stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
			cardHeaders("GET", "/a2a/team-a/planner/.well-known/agent-card.json"),
		}}
		if err := s.Process(stream); err != nil {
			t.Fatalf("%s: Process: %v", name, err)
		}
		if _, ok := stream.sent[0].Response.(*extprocv3.ProcessingResponse_RequestHeaders); !ok {
			t.Errorf("%s: response = %T, want request_headers CONTINUE", name, stream.sent[0].Response)
		}
	}
}
