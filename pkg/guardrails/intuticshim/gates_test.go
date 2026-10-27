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

package intuticshim

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeApprovals is the operator's approvals API with one ApprovalRequest per signature, in phase.
type fakeApprovals struct {
	mu      sync.Mutex
	phase   string
	created []approvalCreateRequest
}

func (f *fakeApprovals) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		if r.Method == http.MethodPost {
			var body approvalCreateRequest
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.created = append(f.created, body)
			w.WriteHeader(http.StatusCreated)
		}
		_ = json.NewEncoder(w).Encode(approvalResponse{Namespace: "team", Name: "a-approval-1", Phase: f.phase, ExpiresAt: expires})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeApprovals) set(phase string) { f.mu.Lock(); f.phase = phase; f.mu.Unlock() }

const gateHoldJSON = `{"holds":[{"v":1,"holdId":"hold_1","reason":"sop.local.review_before.reverse","tool":"reverse","sessionId":"s1",` +
	`"workspaceId":"","toolNameNormalized":"reverse","targetHash":"abc","context":{}}]}`

func gateCall(p *Proxy, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	return rec
}

func bypasses(t *testing.T, p *Proxy) []gateBypass {
	t.Helper()
	var out struct {
		OK       bool         `json:"ok"`
		Bypasses []gateBypass `json:"bypasses"`
	}
	rec := gateCall(p, http.MethodGet, gateBypassesPath, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || !out.OK {
		t.Fatalf("approved-bypasses answered %d %s", rec.Code, rec.Body)
	}
	return out.Bypasses
}

// A gate's hold becomes an ApprovalRequest for the tool, and the identical call is let through
// once a person approves it: the gate matches its own workspace, rule, tool and argument hash.
func TestAGateHoldWaitsOnAnApprovalRequest(t *testing.T) {
	f := &fakeApprovals{phase: "Pending"}
	p := NewProxy("http://127.0.0.1:1", testUpstreamKey, Config{})
	p.ApprovalsAPIURL, p.Namespace, p.AgentName = f.server(t).URL, "team", "a"
	var events []AuditEvent
	p.AuditFunc = func(e AuditEvent) { events = append(events, e) }

	if rec := gateCall(p, http.MethodPost, gateDecisionsPath, gateHoldJSON); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"accepted":1`) {
		t.Fatalf("decisions answered %d %s", rec.Code, rec.Body)
	}
	if len(f.created) != 1 || f.created[0].Subject.Kind != "ToolCall" || f.created[0].Subject.Tool != "reverse" ||
		f.created[0].Subject.RiskClasses[0] != "intutic.sop.local.review_before.reverse" {
		t.Fatalf("ApprovalRequests = %+v, want one ToolCall for reverse, Intutic's rule its risk class", f.created)
	}
	if got := bypasses(t, p); len(got) != 0 {
		t.Errorf("pending: bypasses %+v, want none", got)
	}
	f.set("Approved")
	got := bypasses(t, p)
	if len(got) != 1 || got[0].SOPRuleID != "sop.local.review_before.reverse" || got[0].ToolNameNormalized != "reverse" ||
		got[0].TargetHash != "abc" || got[0].HoldID != "hold_1" || got[0].WorkspaceID != "" {
		t.Errorf("approved: bypasses %+v, want the hold's", got)
	}
	f.set("Denied")
	if got := bypasses(t, p); len(got) != 0 {
		t.Errorf("denied: bypasses %+v, want none", got)
	}
	if len(events) == 0 || events[0].Verdict != "HOLD_CREATED" || events[0].Direction != directionTool {
		t.Errorf("audit = %+v, want the hold recorded", events)
	}
}

// With no approvals API there is nothing to wait on: the hold is recorded and the call stays held.
func TestAGateHoldWithoutApprovalsStaysHeld(t *testing.T) {
	p := NewProxy("http://127.0.0.1:1", testUpstreamKey, Config{})
	var events []AuditEvent
	p.AuditFunc = func(e AuditEvent) { events = append(events, e) }
	rec := gateCall(p, http.MethodPost, gateDecisionsPath, gateHoldJSON)
	if !strings.Contains(rec.Body.String(), `"accepted":0`) || len(bypasses(t, p)) != 0 {
		t.Errorf("decisions answered %s; want the hold dropped and no bypass", rec.Body)
	}
	if len(events) != 1 || events[0].Verdict != "HOLD" {
		t.Errorf("audit = %+v, want one HOLD", events)
	}
}

func TestGateEventsAreTheGuardiansDecisions(t *testing.T) {
	p := NewProxy("http://127.0.0.1:1", testUpstreamKey, Config{})
	var events []AuditEvent
	p.AuditFunc = func(e AuditEvent) { events = append(events, e) }
	body := `{"events":[` +
		`{"event":"tool_allowed","toolName":"echo","sessionId":"s1"},` +
		`{"event":"tool_held","toolName":"reverse","reason":"Held for human review: reverse [sop.local.review_before.reverse]","sessionId":"s1"},` +
		`{"event":"tool_blocked","toolName":"Bash","reason":"rm -rf refused","ruleId":"floor.destructive","sessionId":"s1"},` +
		`{"event":"hold_approved_bypass_used","toolName":"reverse","reason":"Approved bypass for sop.local.review_before.reverse — approved by x","sessionId":"s1"}]}`
	if rec := gateCall(p, http.MethodPost, gateEventsPath, body); rec.Code != http.StatusOK {
		t.Fatalf("hook-events answered %d", rec.Code)
	}
	if len(events) != 3 || events[0].Rule != "intutic.sop.local.review_before.reverse" || events[0].Verdict != "HOLD" ||
		events[1].Rule != "intutic.floor.destructive" || events[1].Verdict != auditKill || events[1].Direction != directionTool ||
		events[2].Rule != "intutic.sop.local.review_before.reverse" || events[2].Verdict != "HOLD_APPROVED" {
		t.Errorf("audit = %+v, want the hold and the refusal, not the allowed call", events)
	}
}
