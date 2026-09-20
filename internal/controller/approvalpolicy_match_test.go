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

package controller

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

func TestMatchesApprovalPolicy(t *testing.T) {
	usd := func(s string) *resource.Quantity {
		q := resource.MustParse(s)
		return &q
	}

	cases := []struct {
		name    string
		match   platformv1alpha1.ApprovalMatch
		subject platformv1alpha1.ApprovalSubject
		agent   *platformv1alpha1.ManagedAgent
		want    bool
	}{
		{
			name:    "glob toolPatterns match",
			match:   platformv1alpha1.ApprovalMatch{ToolPatterns: []string{"delete-*"}},
			subject: platformv1alpha1.ApprovalSubject{Tool: "delete-database"},
			want:    true,
		},
		{
			name:    "glob toolPatterns no match",
			match:   platformv1alpha1.ApprovalMatch{ToolPatterns: []string{"delete-*"}},
			subject: platformv1alpha1.ApprovalSubject{Tool: "read-database"},
			want:    false,
		},
		{
			name:    "exact toolPatterns entry matches literally",
			match:   platformv1alpha1.ApprovalMatch{ToolPatterns: []string{"send-email"}},
			subject: platformv1alpha1.ApprovalSubject{Tool: "send-email"},
			want:    true,
		},
		{
			name:    "usdThreshold met (equal)",
			match:   platformv1alpha1.ApprovalMatch{USDThreshold: usd("10")},
			subject: platformv1alpha1.ApprovalSubject{EstimatedUSD: usd("10")},
			want:    true,
		},
		{
			name:    "usdThreshold met (above)",
			match:   platformv1alpha1.ApprovalMatch{USDThreshold: usd("10")},
			subject: platformv1alpha1.ApprovalSubject{EstimatedUSD: usd("15")},
			want:    true,
		},
		{
			name:    "usdThreshold not met",
			match:   platformv1alpha1.ApprovalMatch{USDThreshold: usd("10")},
			subject: platformv1alpha1.ApprovalSubject{EstimatedUSD: usd("5")},
			want:    false,
		},
		{
			name:    "usdThreshold set but subject carries no estimate — never matches",
			match:   platformv1alpha1.ApprovalMatch{USDThreshold: usd("10")},
			subject: platformv1alpha1.ApprovalSubject{},
			want:    false,
		},
		{
			name:    "riskClasses intersect",
			match:   platformv1alpha1.ApprovalMatch{RiskClasses: []string{"pii", "high"}},
			subject: platformv1alpha1.ApprovalSubject{RiskClasses: []string{"high"}},
			want:    true,
		},
		{
			name:    "riskClasses disjoint",
			match:   platformv1alpha1.ApprovalMatch{RiskClasses: []string{"pii"}},
			subject: platformv1alpha1.ApprovalSubject{RiskClasses: []string{"high"}},
			want:    false,
		},
		{
			name:  "agentSelector matches the ManagedAgent's own labels",
			match: platformv1alpha1.ApprovalMatch{AgentSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "prod"}}},
			agent: &platformv1alpha1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"tier": "prod"}}},
			want:  true,
		},
		{
			name:  "agentSelector set but agent labels don't match",
			match: platformv1alpha1.ApprovalMatch{AgentSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "prod"}}},
			agent: &platformv1alpha1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"tier": "dev"}}},
			want:  false,
		},
		{
			name:  "agentSelector set but agent is nil (unresolved) — never matches",
			match: platformv1alpha1.ApprovalMatch{AgentSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "prod"}}},
			agent: nil,
			want:  false,
		},
		{
			name: "criteria are OR'd — one non-matching criterion doesn't block another matching one",
			match: platformv1alpha1.ApprovalMatch{
				ToolPatterns: []string{"never-matches-*"},
				USDThreshold: usd("10"),
			},
			subject: platformv1alpha1.ApprovalSubject{Tool: "some-tool", EstimatedUSD: usd("20")},
			want:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			policy := &platformv1alpha1.ApprovalPolicy{Spec: platformv1alpha1.ApprovalPolicySpec{Match: tc.match}}
			got := matchesApprovalPolicy(policy, tc.subject, tc.agent)
			if got != tc.want {
				t.Errorf("matchesApprovalPolicy() = %v, want %v", got, tc.want)
			}
		})
	}
}
