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
	"testing"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"

	"github.com/ishangupta-ds/agent-idp/pkg/guardrails"
)

// mockApprovalsAPI stands in for internal/controller.ApprovalsAPIServer — a minimal
// POST-create double whose response phase/status a test controls directly. This hook never
// polls (see resolveHold's own doc), so unlike intuticshim's identically-named test double,
// there is no GET handler to fake.
func mockApprovalsAPI(t *testing.T, createStatus int, responsePhase string) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/approvals", func(w http.ResponseWriter, r *http.Request) {
		var body approvalCreateRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(createStatus)
		_ = json.NewEncoder(w).Encode(approvalResponse{Namespace: body.Namespace, Name: "the-request", Phase: responsePhase})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func holdStream() *fakeStream {
	return &fakeStream{recvQueue: []*extprocv3.ProcessingRequest{
		headersRequest("/a2a/default/my-agent/"),
		bodyRequest(`{}`),
	}}
}

func processAndGetResponse(t *testing.T, s *Server, stream *fakeStream) *extprocv3.ProcessingResponse_ImmediateResponse {
	t.Helper()
	if err := s.Process(stream); err != nil {
		t.Fatalf("Process: %v", err)
	}
	return stream.sent[1].Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
}

func TestServer_ResolveHold_UnconfiguredBlocksImmediately(t *testing.T) {
	s := &Server{Resolver: &fakeResolver{ok: true, provider: fakeProvider{verdict: guardrails.Verdict{Action: guardrails.ActionHold, Reason: "held"}}}}
	resp := processAndGetResponse(t, s, holdStream())
	if resp.ImmediateResponse.Status.Code != 403 {
		t.Errorf("status = %v, want 403 (no ApprovalsAPIURL configured — same as pre-M18)", resp.ImmediateResponse.Status.Code)
	}
}

func TestServer_ResolveHold_FreshlyCreatedBlocks(t *testing.T) {
	approvalsURL := mockApprovalsAPI(t, http.StatusCreated, "")
	s := &Server{
		Resolver:        &fakeResolver{ok: true, provider: fakeProvider{verdict: guardrails.Verdict{Action: guardrails.ActionHold, Rule: "dlp.secret", Reason: "held"}}},
		ApprovalsAPIURL: approvalsURL,
	}
	resp := processAndGetResponse(t, s, holdStream())
	if resp.ImmediateResponse.Status.Code != 403 {
		t.Errorf("status = %v, want 403 (a freshly created ApprovalRequest starts unresolved)", resp.ImmediateResponse.Status.Code)
	}
}

func TestServer_ResolveHold_DedupHitStillPendingBlocks(t *testing.T) {
	approvalsURL := mockApprovalsAPI(t, http.StatusConflict, "Pending")
	s := &Server{
		Resolver:        &fakeResolver{ok: true, provider: fakeProvider{verdict: guardrails.Verdict{Action: guardrails.ActionHold, Rule: "dlp.secret", Reason: "held"}}},
		ApprovalsAPIURL: approvalsURL,
	}
	resp := processAndGetResponse(t, s, holdStream())
	if resp.ImmediateResponse.Status.Code != 403 {
		t.Errorf("status = %v, want 403 (still Pending)", resp.ImmediateResponse.Status.Code)
	}
}

func TestServer_ResolveHold_DedupHitAlreadyApprovedContinues(t *testing.T) {
	approvalsURL := mockApprovalsAPI(t, http.StatusConflict, "Approved")
	s := &Server{
		Resolver:        &fakeResolver{ok: true, provider: fakeProvider{verdict: guardrails.Verdict{Action: guardrails.ActionHold, Rule: "dlp.secret", Reason: "held", Payload: []byte(`{"ok":true}`)}}},
		ApprovalsAPIURL: approvalsURL,
	}
	if err := s.Process(holdStream()); err != nil {
		t.Fatalf("Process: %v", err)
	}
}

func TestServer_ResolveHold_CreateFailureBlocks(t *testing.T) {
	approvalsURL := mockApprovalsAPI(t, http.StatusInternalServerError, "")
	s := &Server{
		Resolver:        &fakeResolver{ok: true, provider: fakeProvider{verdict: guardrails.Verdict{Action: guardrails.ActionHold, Rule: "dlp.secret", Reason: "held"}}},
		ApprovalsAPIURL: approvalsURL,
	}
	resp := processAndGetResponse(t, s, holdStream())
	if resp.ImmediateResponse.Status.Code != 403 {
		t.Errorf("status = %v, want 403 (create failure must fail closed)", resp.ImmediateResponse.Status.Code)
	}
}
