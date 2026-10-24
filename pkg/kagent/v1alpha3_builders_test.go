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

package kagent

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/intutic/agent-idp/pkg/harness"
)

const testADKImage = "ghcr.io/kagent-dev/kagent/golang-adk@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func testInputs() HarnessInputs {
	return HarnessInputs{WorkloadImage: testADKImage, WorkerPool: "kagent-default", SnapshotLocation: "s3://ate-snapshots/kagent"}
}

func TestParseAPIVersion(t *testing.T) {
	for _, in := range []string{"", "v1alpha3"} {
		if got, err := ParseAPIVersion(in); err != nil || got != V1alpha3 {
			t.Errorf("ParseAPIVersion(%q) = %v, %v; want kagent 1.0", in, got, err)
		}
	}
	for _, in := range []string{"v1alpha2", "v1beta1"} {
		if _, err := ParseAPIVersion(in); err == nil {
			t.Errorf("ParseAPIVersion(%q) must be an error: kagent 0.10's v1alpha2 is no longer supported, and an unknown version is never a silent default", in)
		}
	}
	if (API{}).ModelConfigGVK() != V1alpha3.ModelConfigGVK() || V1alpha3.ModelConfigGVK().Group != GroupV1 {
		t.Error("the zero API must be kagent 1.0's, in group api.kagent.dev")
	}
	if got := V1alpha3.AgentTemplateGVK().String(); got != "api.kagent.dev/v1alpha3, Kind=AgentTemplate" {
		t.Errorf("AgentTemplateGVK = %s", got)
	}
	if got := ControllerGRPCEndpoint(""); got != "grpc://kagent-controller.kagent.svc.cluster.local:8083" {
		t.Errorf("ControllerGRPCEndpoint = %s", got)
	}
}

func TestBuildAgentTemplate(t *testing.T) {
	ma := testAgent("coding-helper")
	u, err := BuildAgentTemplate(V1alpha3, ma, []map[string]any{BuildMCPToolBinding("mock-mcp", []string{"echo"})})
	if err != nil {
		t.Fatal(err)
	}
	if u.GroupVersionKind() != V1alpha3.AgentTemplateGVK() || u.GetName() != "coding-helper" {
		t.Errorf("identity = %s %s", u.GroupVersionKind(), u.GetName())
	}
	if u.GetLabels()[AgentLabelKey] != "coding-helper" {
		t.Errorf("labels = %v, want the agent label the Harness selects on", u.GetLabels())
	}
	model, _, _ := unstructured.NestedString(u.Object, "spec", "modelConfig", "name")
	if model != "coding-helper-model" {
		t.Errorf("modelConfig.name = %q", model)
	}
	prompt, _, _ := unstructured.NestedString(u.Object, "spec", "systemPrompt")
	if prompt != ma.Spec.Harness.SystemMessage {
		t.Errorf("systemPrompt = %q", prompt)
	}
	tools, _, _ := unstructured.NestedSlice(u.Object, "spec", "tools")
	if len(tools) != 1 {
		t.Fatalf("tools = %v", tools)
	}
	mcp := tools[0].(map[string]any)["mcp"].(map[string]any)
	server := mcp["server"].(map[string]any)
	if server["kind"] != "RemoteMCPServer" || server["name"] != "mock-mcp" {
		t.Errorf("server = %v (must be kind RemoteMCPServer, no apiGroup)", server)
	}
	if _, has := server["apiGroup"]; has {
		t.Error("apiGroup must be absent: the CRD's CEL refuses it")
	}
	if _, has := mcp["requireApproval"]; has {
		t.Error("requireApproval is left to ApprovalPolicy, never set here")
	}
	for _, key := range []string{"declarative", "byo", "type"} {
		if _, found, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", key); found {
			t.Errorf("v1alpha2 field %q leaked into the AgentTemplate", key)
		}
	}

	long := testAgent(strings.Repeat("a", 64))
	if _, err := BuildAgentTemplate(V1alpha3, long, nil); err == nil {
		t.Error("a 64-character name cannot be a label value and must be refused")
	}
}

func TestBuildKagentHarness(t *testing.T) {
	ma := testAgent("coding-helper")
	u, err := BuildKagentHarness(V1alpha3, ma, testInputs())
	if err != nil {
		t.Fatal(err)
	}
	if u.GroupVersionKind() != V1alpha3.HarnessGVK() || u.GetName() != "coding-helper-harness" {
		t.Errorf("identity = %s %s", u.GroupVersionKind(), u.GetName())
	}
	if _, found, _ := unstructured.NestedMap(u.Object, "spec", "kagent"); !found {
		t.Error("spec.kagent must be present (the runtime choice)")
	}
	for _, other := range []string{"byo", "claude", "codex"} {
		if _, found, _ := unstructured.NestedMap(u.Object, "spec", other); found {
			t.Errorf("spec.%s must be absent: exactly one runtime", other)
		}
	}
	image, _, _ := unstructured.NestedString(u.Object, "spec", "workload", "image")
	pool, _, _ := unstructured.NestedString(u.Object, "spec", "substrate", "workerPoolRef", "name")
	loc, _, _ := unstructured.NestedString(u.Object, "spec", "substrate", "snapshotPolicy", "location")
	if image != testADKImage || pool != "kagent-default" || loc != "s3://ate-snapshots/kagent" {
		t.Errorf("workload/substrate = %s %s %s", image, pool, loc)
	}
	if _, found, _ := unstructured.NestedMap(u.Object, "spec", "allowedAgentTemplates"); found {
		t.Error("kagent 1.0.0-alpha5 removed allowedAgentTemplates: the Agent names its Harness instead")
	}
	if _, found, _ := unstructured.NestedSlice(u.Object, "spec", "env"); found {
		t.Error("no Harness.env: it is per-runtime, and our contract's env is per-agent")
	}

	for name, in := range map[string]HarnessInputs{
		"unpinned image": {WorkloadImage: "ghcr.io/kagent-dev/kagent/golang-adk:1.0.0-alpha2", WorkerPool: "p", SnapshotLocation: "s3://x"},
		"no pool":        {WorkloadImage: testADKImage, SnapshotLocation: "s3://x"},
		"no snapshot":    {WorkloadImage: testADKImage, WorkerPool: "p"},
	} {
		if _, err := BuildKagentHarness(V1alpha3, ma, in); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestBuildAgent(t *testing.T) {
	ma := testAgent("coding-helper")
	u, err := BuildAgent(V1alpha3, ma)
	if err != nil {
		t.Fatal(err)
	}
	if u.GroupVersionKind() != (schema.GroupVersionKind{Group: GroupV1, Version: "v1alpha3", Kind: "Agent"}) || u.GetName() != "coding-helper" {
		t.Errorf("identity = %s %s", u.GroupVersionKind(), u.GetName())
	}
	harnessRef, _, _ := unstructured.NestedString(u.Object, "spec", "harnessRef", "name")
	templateRef, _, _ := unstructured.NestedString(u.Object, "spec", "template", "ref", "name")
	if harnessRef != HarnessName(ma) || templateRef != AgentTemplateName(ma) {
		t.Errorf("spec = %v", u.Object["spec"])
	}
}

func TestAgentReadyV1(t *testing.T) {
	cond := func(typ, status, reason, msg string) map[string]any {
		return map[string]any{"type": typ, "status": status, "reason": reason, "message": msg}
	}
	agent := func(revision string, conds ...map[string]any) *unstructured.Unstructured {
		cs := make([]any, len(conds))
		for i, c := range conds {
			cs[i] = c
		}
		u := &unstructured.Unstructured{Object: map[string]any{}}
		u.SetName("a")
		_ = unstructured.SetNestedSlice(u.Object, cs, "status", "conditions")
		if revision != "" {
			_ = unstructured.SetNestedField(u.Object, revision, "status", "latestSuccessfulRevision")
		}
		return u
	}
	if ready, _, msg := AgentReadyV1(agent("")); ready || !strings.Contains(msg, "no Ready condition") {
		t.Errorf("no status: %v %q", ready, msg)
	}
	if ready, _, msg := AgentReadyV1(agent("", cond("Ready", "False", "ActorTemplatePending", "waiting for the golden snapshot"))); ready ||
		!strings.HasPrefix(msg, "ActorTemplatePending: ") {
		t.Errorf("pending: %v %q", ready, msg)
	}
	if ready, _, msg := AgentReadyV1(agent("", cond("ResolvedRefs", "False", "WorkerPoolNotFound", "pool x"))); ready ||
		!strings.Contains(msg, "WorkerPoolNotFound") {
		t.Errorf("resolvedrefs failure: %v %q", ready, msg)
	}
	if ready, rev, _ := AgentReadyV1(agent("abc", cond("Ready", "True", "Ready", "ok"))); !ready || rev != "abc" {
		t.Errorf("ready: %v %q", ready, rev)
	}
}

func TestBuildBYOHarness(t *testing.T) {
	const image = "localhost:5001/harness-langgraph@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	ma := testAgent("coding-helper")
	turnTimeout := int32(900)
	ma.Spec.Harness.TurnTimeoutSeconds = &turnTimeout
	c := harness.Container{Image: image, Command: []string{"python3", "/app/main.py"}, Args: []string{"--verbose"},
		Env: []corev1.EnvVar{{Name: "LOG_LEVEL", Value: "debug"}}}
	u, err := BuildBYOHarness(V1alpha3, ma, testInputs(), c, "http://gw.agentidp-system/a2a/ns/coding-helper/")
	if err != nil {
		t.Fatal(err)
	}
	if u.GroupVersionKind() != V1alpha3.HarnessGVK() || u.GetName() != "coding-helper-harness" {
		t.Errorf("identity = %s %s", u.GroupVersionKind(), u.GetName())
	}
	if _, ok, _ := unstructured.NestedMap(u.Object, "spec", "byo"); !ok {
		t.Error("spec.byo must be set: kagent runs the image as a byo runtime")
	}
	if _, ok, _ := unstructured.NestedMap(u.Object, "spec", "kagent"); ok {
		t.Error("spec.kagent and spec.byo are exclusive")
	}
	command, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "workload", "command")
	args, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "workload", "args")
	if !slices.Equal(command, []string{BridgeCommand}) || !slices.Equal(args, []string{"--", "python3", "/app/main.py", "--verbose"}) {
		t.Errorf("workload command %v args %v: the bridge runs the harness's command after --", command, args)
	}
	env, _, _ := unstructured.NestedSlice(u.Object, "spec", "env")
	want := []any{map[string]any{"name": "LOG_LEVEL", "value": "debug"},
		map[string]any{"name": harness.A2AURLEnvVar, "value": "http://gw.agentidp-system/a2a/ns/coding-helper/"},
		map[string]any{"name": harness.TurnTimeoutEnvVar, "value": "900"}}
	if !reflect.DeepEqual(env, want) {
		t.Errorf("env = %v", env)
	}
	pool, _, _ := unstructured.NestedString(u.Object, "spec", "substrate", "workerPoolRef", "name")
	if pool != "kagent-default" {
		t.Errorf("workerPoolRef %q", pool)
	}

	for name, bad := range map[string]harness.Container{
		"pinned by digest":    {Image: "localhost:5001/harness-langgraph:dev", Command: c.Command},
		"harness's command":   {Image: image},
		"literal values only": {Image: image, Command: c.Command, Env: []corev1.EnvVar{{Name: "K", ValueFrom: &corev1.EnvVarSource{}}}},
	} {
		if _, err := BuildBYOHarness(V1alpha3, ma, testInputs(), bad, ""); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
