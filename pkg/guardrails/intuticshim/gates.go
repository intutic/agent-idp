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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Intutic's tool-call gates (GuardrailPolicy spec.intutic.toolGates) run in the sandbox,
// standalone, and the guardian is their control plane: it serves the three routes of Intutic's
// published API the gates call (apps/docs/public/openapi.json, v3.0.5), from the platform's own
// approvals.
//
//   - POST /api/v1/decisions records the holds a gate placed (a review_before: or closed_lanes:
//     call). Each becomes an ApprovalRequest, kind ToolCall, for the tool, with the gate's rule
//     as its risk class, keyed by the rule, the tool and the call's arguments: an identical
//     retry rejoins it.
//   - GET /api/v1/decisions/approved-bypasses answers the holds whose ApprovalRequest was
//     approved, until it expires. A gate lets through only the identical call.
//   - POST /api/v1/hook-events records the gates' refusals, holds and approved retries as the
//     guardian's decisions, direction "tool".
//
// No ApprovalPolicy matching the hold, or no approvals API, leaves the call held: a rule that
// says a person must approve is not met by nobody being asked.
const (
	gateDecisionsPath = "/api/v1/decisions"
	gateBypassesPath  = "/api/v1/decisions/approved-bypasses"
	gateEventsPath    = "/api/v1/hook-events"
	// directionTool is a decision about a tool call, where the guardian's own are about a model
	// call's request or response.
	directionTool = "tool"
)

// gateHold is one hold a gate recorded, as its POST /api/v1/decisions body carries it.
type gateHold struct {
	HoldID               string `json:"holdId"`
	Reason               string `json:"reason"` // the rule id: sop.local.review_before.<token>
	Tool                 string `json:"tool"`
	SessionID            string `json:"sessionId"`
	WorkspaceID          string `json:"workspaceId"`
	ToolNameNormalized   string `json:"toolNameNormalized"`
	TargetHash           string `json:"targetHash"`
	approvalNS, approval string
	expiresAt            string
}

// gateBypass is one row of GET /api/v1/decisions/approved-bypasses.
type gateBypass struct {
	WorkspaceID        string `json:"workspaceId"`
	SOPRuleID          string `json:"sopRuleId"`
	ToolNameNormalized string `json:"toolNameNormalized"`
	TargetHash         string `json:"targetHash"`
	HoldID             string `json:"holdId"`
	DecidedBy          string `json:"decidedBy"`
	DecidedAt          string `json:"decidedAt"`
	ExpiresAt          string `json:"expiresAt"`
}

// gateHolds are the holds this guardian's gates recorded, by key. Lost on a restart, which costs
// nothing: the gate's retry, held again, rejoins the same ApprovalRequest.
type gateHolds struct {
	mu    sync.Mutex
	holds map[string]*gateHold
}

func (h *gateHold) key() string {
	return h.Reason + "|" + h.ToolNameNormalized + "|" + h.TargetHash
}

// ServeGates answers the gates' routes, reporting whether r was for one: the model proxy's own
// port serves them, and a vendor-hosted model's egress gateway (whose sandbox has no sidecar).
func (p *Proxy) ServeGates(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.URL.Path == gateDecisionsPath && r.Method == http.MethodPost:
		p.recordGateHolds(w, r)
	case r.URL.Path == gateBypassesPath && r.Method == http.MethodGet:
		p.serveGateBypasses(w, r)
	case r.URL.Path == gateEventsPath && r.Method == http.MethodPost:
		p.recordGateEvents(w, r)
	default:
		return false
	}
	return true
}

func (p *Proxy) recordGateHolds(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Holds []gateHold `json:"holds"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBufferedBody)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid holds: "+err.Error())
		return
	}
	accepted := 0
	for i := range body.Holds {
		h := body.Holds[i]
		if h.Reason == "" || h.Tool == "" {
			continue
		}
		if p.requestGateApproval(r.Context(), &h) {
			accepted++
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"accepted": accepted, "dropped": len(body.Holds) - accepted, "entryIds": []string{}})
}

// requestGateApproval makes the ApprovalRequest a hold waits on and remembers the hold, reporting
// whether there is one to wait on.
func (p *Proxy) requestGateApproval(ctx context.Context, h *gateHold) bool {
	if p.ApprovalsAPIURL == "" || p.Namespace == "" || p.AgentName == "" {
		p.audit(AuditEvent{Rule: intuticRuleID("", h.Reason), Verdict: "HOLD", Direction: directionTool, Session: h.SessionID,
			Reason: "the Intutic gate held " + h.Tool + "; no approvals API is configured, so it stays held"})
		return false
	}
	ar, err := p.createApproval(ctx, approvalCreateRequest{
		Namespace: p.Namespace, AgentRef: p.AgentName, Signature: "intutic-gate:" + h.key(),
		Subject: approvalSubject{Kind: "ToolCall", Tool: h.Tool, Summary: "Intutic gate: " + h.Reason,
			RiskClasses: []string{intuticRuleID("", h.Reason)}},
	})
	if err != nil {
		p.audit(AuditEvent{Rule: intuticRuleID("", h.Reason), Verdict: "HOLD", Direction: directionTool, Session: h.SessionID,
			Reason: "the Intutic gate held " + h.Tool + "; no ApprovalRequest could be made (" + err.Error() + "), so it stays held"})
		return false
	}
	h.approvalNS, h.approval, h.expiresAt = ar.Namespace, ar.Name, ar.ExpiresAt
	p.gateHolds.mu.Lock()
	if p.gateHolds.holds == nil {
		p.gateHolds.holds = map[string]*gateHold{}
	}
	p.gateHolds.holds[h.key()] = h
	p.gateHolds.mu.Unlock()
	p.audit(AuditEvent{Rule: intuticRuleID("", h.Reason), Verdict: "HOLD_CREATED", Direction: directionTool, Session: h.SessionID,
		Reason: fmt.Sprintf("the Intutic gate held %s: ApprovalRequest %s/%s", h.Tool, ar.Namespace, ar.Name)})
	return true
}

// createApproval POSTs one ApprovalRequest to the operator's approvals API: a new one, or (409)
// the one already open for the same signature.
func (p *Proxy) createApproval(ctx context.Context, body approvalCreateRequest) (approvalResponse, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return approvalResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.ApprovalsAPIURL+"/v1/approvals", strings.NewReader(string(raw)))
	if err != nil {
		return approvalResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.httpClient().Do(req)
	if err != nil {
		return approvalResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return approvalResponse{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var ar approvalResponse
	if err := json.NewDecoder(resp.Body).Decode(&ar); err != nil || ar.Name == "" {
		return approvalResponse{}, fmt.Errorf("decoding the ApprovalRequest: %v", err)
	}
	return ar, nil
}

// serveGateBypasses answers every remembered hold whose ApprovalRequest is approved and not yet
// expired, dropping the ones denied or expired.
func (p *Proxy) serveGateBypasses(w http.ResponseWriter, r *http.Request) {
	p.gateHolds.mu.Lock()
	holds := make([]*gateHold, 0, len(p.gateHolds.holds))
	for _, h := range p.gateHolds.holds {
		holds = append(holds, h)
	}
	p.gateHolds.mu.Unlock()

	bypasses := []gateBypass{}
	now := p.nowFunc()
	for _, h := range holds {
		phase, ok := p.pollApproval(r.Context(), h.approvalNS, h.approval)
		if !ok {
			continue
		}
		switch phase {
		case "Approved":
			expires, err := time.Parse(time.RFC3339, h.expiresAt)
			if err != nil || !now.Before(expires) {
				p.forgetGateHold(h)
				continue
			}
			bypasses = append(bypasses, gateBypass{
				WorkspaceID: h.WorkspaceID, SOPRuleID: h.Reason, ToolNameNormalized: h.ToolNameNormalized, TargetHash: h.TargetHash,
				HoldID: h.HoldID, DecidedBy: "ApprovalRequest " + h.approvalNS + "/" + h.approval,
				DecidedAt: now.UTC().Format(time.RFC3339), ExpiresAt: expires.UTC().Format(time.RFC3339),
			})
		case "Denied", "Expired":
			p.forgetGateHold(h)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "bypasses": bypasses})
}

func (p *Proxy) forgetGateHold(h *gateHold) {
	p.gateHolds.mu.Lock()
	defer p.gateHolds.mu.Unlock()
	if p.gateHolds.holds[h.key()] == h {
		delete(p.gateHolds.holds, h.key())
	}
}

// gateEventVerdicts maps the gate events that are decisions to the verdict they record. A call
// the gate allowed is none.
var gateEventVerdicts = map[string]string{
	"tool_blocked":              auditKill,
	"tool_held":                 "HOLD",
	"hold_approved_bypass_used": "HOLD_APPROVED",
}

// recordGateEvents records the gates' decisions (POST /api/v1/hook-events, {"events": [...]}).
func (p *Proxy) recordGateEvents(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Events []struct {
			Event     string `json:"event"`
			ToolName  string `json:"toolName"`
			Reason    string `json:"reason"`
			RuleID    string `json:"ruleId"`
			SessionID string `json:"sessionId"`
		} `json:"events"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBufferedBody)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid events: "+err.Error())
		return
	}
	for _, e := range body.Events {
		verdict, ok := gateEventVerdicts[e.Event]
		if !ok {
			continue
		}
		rule := e.RuleID
		if rule == "" {
			rule = gateRuleFromReason(e.Reason)
		}
		p.audit(AuditEvent{Rule: intuticRuleID(e.Event, rule), Verdict: verdict, Direction: directionTool, Session: e.SessionID,
			Reason: truncate("Intutic gate, "+e.ToolName+": "+e.Reason, 300)})
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"ok":true}`)
}

// gateRuleFromReason is the rule id a gate's reason names: the one it ends with ("…
// [sop.local.review_before.x]"), or an approved retry's ("Approved bypass for <rule> — …"), else "".
func gateRuleFromReason(reason string) string {
	if rest, ok := strings.CutPrefix(reason, "Approved bypass for "); ok {
		return strings.Fields(rest + " ")[0]
	}
	i, j := strings.LastIndex(reason, "["), strings.LastIndex(reason, "]")
	if i < 0 || j < i {
		return ""
	}
	return reason[i+1 : j]
}
