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
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	coltracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/metering/callspan"
)

// externalResolver is a PolicyResolver that knows which agents run off the platform.
type externalResolver struct {
	fakeResolver
	external map[string]bool
	tenant   string
}

func (r *externalResolver) External(_ context.Context, namespace, name string) bool {
	return r.external[namespace+"/"+name]
}

func (r *externalResolver) Tenant(context.Context, string, string) string { return r.tenant }

const sendBody = `{"jsonrpc":"2.0","method":"message/send","params":{"message":{"contextId":"conv-1","parts":[]}}}`

func TestServer_Process_StripsPlatformHeadersACallerSent(t *testing.T) {
	s := &Server{}
	stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequestWith("/a2a/team/helper/", ":method", "POST", "X-Agentidp-Session", "someone-elses", "x-agentidp-agent", "team/other"),
	}}
	if err := s.Process(stream); err != nil {
		t.Fatal(err)
	}
	removed := stream.sent[0].Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response.HeaderMutation.GetRemoveHeaders()
	for _, h := range []string{"authorization", "x-agentidp-session", "x-agentidp-agent"} {
		if !slices.Contains(removed, h) {
			t.Errorf("removed %v, want %s among them: the platform's headers are never a caller's to set", removed, h)
		}
	}
}

func TestServer_Process_SendsNoPlatformHeadersToAnExternalAgent(t *testing.T) {
	resolver := &externalResolver{external: map[string]bool{"team/remote": true}}
	for name, want := range map[string]bool{"remote": false, "helper": true} {
		broker := &fakeSessionBroker{name: name + "-session-1"}
		s := &Server{Sessions: broker, Resolver: resolver}
		stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{headersRequest("/a2a/team/" + name + "/"), bodyRequest(sendBody)}}
		if err := s.Process(stream); err != nil {
			t.Fatal(err)
		}
		if len(broker.calls) != 1 {
			t.Errorf("%s: EnsureSession calls = %v: every agent's conversation has a session and an owner", name, broker.calls)
		}
		body := stream.sent[1].Response.(*extprocv3.ProcessingResponse_RequestBody).RequestBody
		got := body.Response != nil && body.Response.HeaderMutation != nil && len(body.Response.HeaderMutation.SetHeaders) > 0
		if got != want {
			t.Errorf("%s: session headers set = %v, want %v (an External agent never sees the platform's session ids)", name, got, want)
		}
	}
}

func TestServer_Process_CountsEachForwardedSend(t *testing.T) {
	var mu sync.Mutex
	var events []metering.UsageEvent
	ingest := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req coltracev1.ExportTraceServiceRequest
		if err := proto.Unmarshal(raw, &req); err != nil || r.Header.Get("Content-Type") != "application/x-protobuf" {
			t.Errorf("ingest got %q (%v)", r.Header.Get("Content-Type"), err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, span := range ss.Spans {
					events = append(events, metering.MapSpan(rs.Resource.Attributes, span)...)
				}
			}
		}
	}))
	defer ingest.Close()

	calls := callspan.NewSink(ingest.URL)
	s := &Server{Calls: calls, Sessions: &fakeSessionBroker{name: "remote-session-1"},
		Resolver: &externalResolver{external: map[string]bool{"team/remote": true}, tenant: "acme"}}
	for _, body := range []string{sendBody, `{"jsonrpc":"2.0","method":"GetTask","params":{"id":"t1"}}`, sendBody} {
		stream := &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{withCaller(headersRequest("/a2a/team/remote/"), alice), bodyRequest(body)}}
		if err := s.Process(stream); err != nil {
			t.Fatal(err)
		}
	}
	calls.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("events = %+v, want one per send and none for a task call", events)
	}
	e := events[0]
	if e.Meter != metering.MeterA2ACalls || e.Value != 1 || e.Source != metering.SourceGateway || e.Agent != "ma-team-remote" ||
		e.Tenant != "acme" || e.Session != "remote-session-1" || !metering.BillingAuthoritative(e.Meter, e.Source) {
		t.Errorf("event = %+v", e)
	}
	if events[0].IdempotencyKey == events[1].IdempotencyKey {
		t.Error("two calls share an idempotency key and would count once")
	}
}
