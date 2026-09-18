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
	"path"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// matchesApprovalPolicy reports whether a held request matches policy's spec.match — the
// four criteria (toolPatterns, usdThreshold, riskClasses, agentSelector) are OR'd: any ONE
// matching is enough, mirroring ApprovalMatch's own CRD-level "at least one of" CEL rule
// (this is the runtime counterpart to that admission-time requirement — CEL only proves the
// match block isn't EMPTY, this function is what actually evaluates it against a real held
// request). ma may be nil (the agent hasn't been resolved, or agentSelector isn't set on
// any policy in this namespace) — an unset agentSelector never matches regardless.
//
// toolPatterns use path.Match's shell-glob syntax (the same "*"/"?"/"[...]" wildcards
// path.Match and filepath.Match already give every other glob-matching call site in this
// codebase, no new dependency needed for this one).
func matchesApprovalPolicy(policy *platformv1alpha1.ApprovalPolicy, subject platformv1alpha1.ApprovalSubject, ma *platformv1alpha1.ManagedAgent) bool {
	m := policy.Spec.Match

	for _, pattern := range m.ToolPatterns {
		if ok, err := path.Match(pattern, subject.Tool); err == nil && ok {
			return true
		}
	}

	if m.USDThreshold != nil && subject.EstimatedUSD != nil && subject.EstimatedUSD.Cmp(*m.USDThreshold) >= 0 {
		return true
	}

	for _, want := range m.RiskClasses {
		for _, got := range subject.RiskClasses {
			if want == got {
				return true
			}
		}
	}

	if m.AgentSelector != nil && ma != nil {
		selector, err := metav1.LabelSelectorAsSelector(m.AgentSelector)
		if err == nil && selector.Matches(labels.Set(ma.Labels)) {
			return true
		}
	}

	return false
}
