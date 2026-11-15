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

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

func TestSnapshotLocationFor(t *testing.T) {
	o := KagentOptions{SnapshotLocation: "s3://ate-snapshots/kagent"}
	sub := func(loc string) *platformv1beta1.SandboxClass {
		return &platformv1beta1.SandboxClass{Spec: platformv1beta1.SandboxClassSpec{Provider: platformv1beta1.SandboxProviderSubstrate,
			Substrate: &platformv1beta1.SandboxClassSubstrate{SandboxClass: "gvisor", SnapshotLocation: loc}}}
	}
	for name, tc := range map[string]struct {
		class *platformv1beta1.SandboxClass
		want  string
	}{
		"no class":           {nil, "s3://ate-snapshots/kagent"},
		"class without one":  {sub(""), "s3://ate-snapshots/kagent"},
		"class with its own": {sub("s3://ate-snapshots/class-a"), "s3://ate-snapshots/class-a"},
		"agent-sandbox class": {&platformv1beta1.SandboxClass{Spec: platformv1beta1.SandboxClassSpec{Provider: platformv1beta1.SandboxProviderAgentSandbox}},
			"s3://ate-snapshots/kagent"},
	} {
		if got := o.snapshotLocationFor(tc.class); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}
