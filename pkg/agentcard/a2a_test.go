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

package agentcard

import (
	"encoding/json"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

func TestToA2A(t *testing.T) {
	cost := resource.MustParse("0.570001")
	refreshed := metav1.NewTime(time.Date(2026, 9, 17, 6, 0, 0, 0, time.UTC))
	card := &platformv1alpha1.AgentCard{
		ObjectMeta: metav1.ObjectMeta{Name: "planner", Namespace: "team-a"},
		Spec:       platformv1alpha1.AgentCardSpec{AgentRef: "planner"},
		Status: platformv1alpha1.AgentCardStatus{
			Owner:           platformv1alpha1.AgentCardOwner{Tenant: "acme", Workspace: "ws"},
			Purpose:         "Plans release work",
			Endpoint:        "http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/team-a/planner/",
			AgentGeneration: 3,
			Capabilities: []platformv1alpha1.AgentCardCapability{
				{Name: "memory", Kind: "RemoteMCPServer", ToolNames: []string{"memory_read"}, CredentialSource: "spiffe", Bound: true},
				{Name: "broken", Kind: "Service", Bound: false},
			},
			Policies:           platformv1alpha1.AgentCardPolicies{Guardrail: "strict"},
			PermissionsSummary: platformv1alpha1.AgentCardPermissions{Sandboxed: true, EgressDefault: "deny", DLP: "secrets"},
			CostToDateUSD:      &cost,
			RiskScore:          10,
			RiskFactors:        []string{"prompt-injection scanning off (+10)"},
			Dependencies:       []platformv1alpha1.AgentCardDependency{{AgentRef: "researcher", Workflow: "release", Step: "plan"}},
			CurrentState:       platformv1alpha1.PhaseReady,
			LastRefreshed:      &refreshed,
		},
	}

	got := ToA2A(card)
	if got.Name != "planner" || got.Description != "Plans release work" || got.URL != card.Status.Endpoint {
		t.Errorf("identity fields = %q %q %q", got.Name, got.Description, got.URL)
	}
	if len(got.SupportedInterfaces) != 1 || got.SupportedInterfaces[0].URL != card.Status.Endpoint ||
		got.SupportedInterfaces[0].ProtocolBinding != "JSONRPC" {
		t.Errorf("supportedInterfaces = %+v, want the endpoint as a JSONRPC interface (A2A v1.0 shape)", got.SupportedInterfaces)
	}
	if got.Version != "3" || got.ProtocolVersion != A2AProtocolVersion {
		t.Errorf("version = %q protocolVersion = %q", got.Version, got.ProtocolVersion)
	}
	if len(got.Skills) != 1 || got.Skills[0].ID != "memory" {
		t.Fatalf("skills = %+v, want only the bound tool", got.Skills)
	}
	if got.Skills[0].Tags[0] != "remotemcpserver" || got.Skills[0].Tags[1] != "credential:spiffe" {
		t.Errorf("skill tags = %v", got.Skills[0].Tags)
	}
	if len(got.Capabilities.Extensions) != 1 || got.Capabilities.Extensions[0].URI != ExtensionURI {
		t.Fatalf("extensions = %+v", got.Capabilities.Extensions)
	}
	p := got.Capabilities.Extensions[0].Params
	if p.CostToDateUSD != "0.570001" || p.RiskScore != 10 || p.Owner.Tenant != "acme" || p.Namespace != "team-a" {
		t.Errorf("twin params = %+v", p)
	}
	if p.LastRefreshed != "2026-09-17T06:00:00Z" || p.Dependencies[0].AgentRef != "researcher" {
		t.Errorf("twin params = %+v", p)
	}

	// The document must marshal, and required A2A keys must be present even when empty.
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"protocolVersion", "name", "description", "url", "version", "capabilities", "defaultInputModes", "defaultOutputModes", "skills"} {
		if _, ok := doc[key]; !ok {
			t.Errorf("A2A card missing %q", key)
		}
	}
}

func TestToA2A_Defaults(t *testing.T) {
	card := &platformv1alpha1.AgentCard{
		ObjectMeta: metav1.ObjectMeta{Name: "bare", Namespace: "ns"},
		Spec:       platformv1alpha1.AgentCardSpec{AgentRef: "bare"},
	}
	got := ToA2A(card)
	if got.Description != "Agent-IDP managed agent ns/bare" {
		t.Errorf("description = %q", got.Description)
	}
	if got.SupportedInterfaces != nil {
		t.Error("no endpoint yet: no supportedInterfaces")
	}
	if got.Skills == nil {
		t.Error("skills must serialize as [], not null")
	}
	if p := got.Capabilities.Extensions[0].Params; p.CostToDateUSD != "" || p.LastRefreshed != "" {
		t.Errorf("unknown cost/refresh must be omitted, got %+v", p)
	}
}
