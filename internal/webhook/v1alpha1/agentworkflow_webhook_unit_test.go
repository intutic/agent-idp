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

package v1alpha1

import (
	"testing"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

func TestValidateAcyclic(t *testing.T) {
	step := func(name string, deps ...string) platformv1alpha1.AgentWorkflowStep {
		return platformv1alpha1.AgentWorkflowStep{Name: name, AgentRef: "a", Input: "x", Dependencies: deps}
	}

	cases := []struct {
		name    string
		steps   []platformv1alpha1.AgentWorkflowStep
		wantErr bool
	}{
		{"single step, no deps", []platformv1alpha1.AgentWorkflowStep{step("a")}, false},
		{"linear chain", []platformv1alpha1.AgentWorkflowStep{step("a"), step("b", "a"), step("c", "b")}, false},
		{"fan-out then fan-in (diamond)", []platformv1alpha1.AgentWorkflowStep{
			step("a"), step("b", "a"), step("c", "a"), step("d", "b", "c"),
		}, false},
		{"two-step direct cycle", []platformv1alpha1.AgentWorkflowStep{step("a", "b"), step("b", "a")}, true},
		{"three-step cycle", []platformv1alpha1.AgentWorkflowStep{step("a", "c"), step("b", "a"), step("c", "b")}, true},
		{"self-dependency", []platformv1alpha1.AgentWorkflowStep{step("a", "a")}, true},
		{"cycle among a subset, rest fine", []platformv1alpha1.AgentWorkflowStep{
			step("a"), step("b", "c"), step("c", "b"),
		}, true},
		{"dangling dependency (CEL's job, not this webhook's — must not itself be treated as a cycle)",
			[]platformv1alpha1.AgentWorkflowStep{step("a", "does-not-exist")}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			aw := &platformv1alpha1.AgentWorkflow{Spec: platformv1alpha1.AgentWorkflowSpec{Steps: tc.steps}}
			err := validateAcyclic(aw)
			if tc.wantErr && err == nil {
				t.Error("validateAcyclic() = nil, want a cycle error")
			}
			if !tc.wantErr && err != nil {
				t.Errorf("validateAcyclic() = %v, want nil", err)
			}
		})
	}
}
