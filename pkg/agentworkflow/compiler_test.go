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

package agentworkflow

import (
	"flag"
	"os"
	"path/filepath"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	platformv1alpha1 "github.com/intutic/agent-idp/api/v1alpha1"
)

// update regenerates testdata/*.yaml from the current Compile output instead of comparing
// against it — run as `go test ./pkg/agentworkflow/ -run TestCompile_Golden -update` after
// a deliberate, reviewed change to the compiled shape. Mirrors pkg/ray/serveconfig's own
// golden-file harness exactly (same flag name, same testdata/ convention, same raw-string
// comparison) — the second legitimate opaque-rendering site in this repo per the plan.
var update = flag.Bool("update", false, "update golden files")

// testUID is fixed (not a real, random types.UID) so TaskID's own output — and therefore
// the whole golden file — is fully deterministic across runs.
const testUID = types.UID("11111111-1111-1111-1111-111111111111")

func int32Ptr(v int32) *int32 { return &v }

func TestCompile_Golden(t *testing.T) {
	opts := CompileOptions{
		A2ACallerImage:   "ghcr.io/intutic/a2acaller:dev",
		GatewayName:      "agentidp-gateway",
		GatewayNamespace: "agentidp-system",
	}

	cases := []struct {
		name   string
		golden string
		aw     *platformv1alpha1.AgentWorkflow
	}{
		{
			name:   "linear",
			golden: "linear.yaml",
			aw: &platformv1alpha1.AgentWorkflow{
				ObjectMeta: metav1.ObjectMeta{Name: "research-and-summarize", Namespace: "tenant-a", UID: testUID},
				Spec: platformv1alpha1.AgentWorkflowSpec{
					Steps: []platformv1alpha1.AgentWorkflowStep{
						{Name: "research", AgentRef: "researcher", Input: "find recent news about widgets", TimeoutSeconds: int32Ptr(300)},
						{Name: "summarize", AgentRef: "summarizer", Dependencies: []string{"research"},
							Input: "summarize this: {{steps.research.output}}", TimeoutSeconds: int32Ptr(300)},
					},
				},
			},
		},
		{
			name:   "fanout",
			golden: "fanout.yaml",
			aw: &platformv1alpha1.AgentWorkflow{
				ObjectMeta: metav1.ObjectMeta{Name: "multi-source-report", Namespace: "tenant-a", UID: testUID},
				Spec: platformv1alpha1.AgentWorkflowSpec{
					Steps: []platformv1alpha1.AgentWorkflowStep{
						{Name: "fetch-a", AgentRef: "fetcher", Input: "fetch source A", TimeoutSeconds: int32Ptr(300)},
						{Name: "fetch-b", AgentRef: "fetcher", Input: "fetch source B", TimeoutSeconds: int32Ptr(300)},
						{Name: "merge", AgentRef: "merger", Dependencies: []string{"fetch-a", "fetch-b"},
							Input: "merge {{steps.fetch-a.output}} and {{steps.fetch-b.output}}", TimeoutSeconds: int32Ptr(300)},
					},
				},
			},
		},
		{
			name:   "approval-gate",
			golden: "approval-gate.yaml",
			aw: &platformv1alpha1.AgentWorkflow{
				ObjectMeta: metav1.ObjectMeta{Name: "risky-deploy", Namespace: "tenant-a", UID: testUID},
				Spec: platformv1alpha1.AgentWorkflowSpec{
					Steps: []platformv1alpha1.AgentWorkflowStep{
						{Name: "plan", AgentRef: "planner", Input: "plan the deployment", TimeoutSeconds: int32Ptr(300)},
						{Name: "deploy", AgentRef: "deployer", Dependencies: []string{"plan"},
							Input: "execute: {{steps.plan.output}}", TimeoutSeconds: int32Ptr(600),
							ApprovalGate: &platformv1alpha1.AgentWorkflowApprovalGate{PolicyRef: "prod-deploys"}},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wf, err := Compile(tc.aw, opts)
			if err != nil {
				t.Fatalf("Compile: %v", err)
			}
			out, err := yaml.Marshal(wf.Object)
			if err != nil {
				t.Fatalf("marshaling compiled Workflow: %v", err)
			}
			got := string(out)

			path := filepath.Join("testdata", tc.golden)
			if *update {
				if err := os.WriteFile(path, out, 0o644); err != nil {
					t.Fatalf("writing golden file: %v", err)
				}
				return
			}

			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading golden file %s: %v (run with -update to create it)", path, err)
			}
			if got != string(want) {
				t.Fatalf("Compile(%s) does not match golden file %s\n--- got ---\n%s\n--- want ---\n%s", tc.name, path, got, want)
			}
		})
	}
}

func TestSubstituteInput(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{"no placeholder", "plain text", "plain text"},
		{"single placeholder", "use {{steps.research.output}}", "use {{tasks.research.outputs.parameters.output}}"},
		{"multiple placeholders", "{{steps.a.output}} and {{steps.b.output}}",
			"{{tasks.a.outputs.parameters.output}} and {{tasks.b.outputs.parameters.output}}"},
		{"step name with hyphens", "{{steps.fetch-a.output}}", "{{tasks.fetch-a.outputs.parameters.output}}"},
		{"repeated reference to the same step", "{{steps.a.output}} then {{steps.a.output}} again",
			"{{tasks.a.outputs.parameters.output}} then {{tasks.a.outputs.parameters.output}} again"},
		{"malformed placeholder left untouched", "{{steps.a}} is not a valid placeholder", "{{steps.a}} is not a valid placeholder"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := substituteInput(tc.input); got != tc.want {
				t.Errorf("substituteInput(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestCompile_RequiresPersistedUID(t *testing.T) {
	aw := &platformv1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "no-uid-yet", Namespace: "default"},
		Spec: platformv1alpha1.AgentWorkflowSpec{
			Steps: []platformv1alpha1.AgentWorkflowStep{{Name: "a", AgentRef: "agent", Input: "x"}},
		},
	}
	_, err := Compile(aw, CompileOptions{A2ACallerImage: "img"})
	if err == nil {
		t.Error("Compile() with no UID = nil error, want an error")
	}
}

func TestCompile_RequiresA2ACallerImage(t *testing.T) {
	aw := &platformv1alpha1.AgentWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "aw", Namespace: "default", UID: testUID},
		Spec: platformv1alpha1.AgentWorkflowSpec{
			Steps: []platformv1alpha1.AgentWorkflowStep{{Name: "a", AgentRef: "agent", Input: "x"}},
		},
	}
	_, err := Compile(aw, CompileOptions{})
	if err == nil {
		t.Error("Compile() with no A2ACallerImage = nil error, want an error")
	}
}
