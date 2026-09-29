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

	"github.com/intutic/agent-idp/pkg/harness"
)

const testADKImage = "ghcr.io/kagent-dev/kagent/golang-adk@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func testInputs() HarnessInputs {
	return HarnessInputs{WorkloadImage: testADKImage, WorkerPool: "kagent-default", SnapshotLocation: "s3://ate-snapshots/kagent"}
}

func TestParseAPIVersion(t *testing.T) {
	for in, want := range map[string]API{"": V1alpha3, "v1alpha2": V1alpha2, "v1alpha3": V1alpha3} {
		got, err := ParseAPIVersion(in)
		if err != nil || got != want {
			t.Errorf("ParseAPIVersion(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := ParseAPIVersion("v1beta1"); err == nil {
		t.Error("an unknown version must be an error, not a silent default")
	}
	if !(API{}).IsV1alpha3() || !V1alpha3.IsV1alpha3() || (API{}).ModelConfigGVK() != V1alpha3.ModelConfigGVK() {
		t.Error("the zero API must be the v1alpha3 default (kagent 1.0 is the default path since 2026-09-24)")
	}
	if V1alpha2.IsV1alpha3() || V1alpha2.ModelConfigGVK() != ModelConfigGVK {
		t.Error("v1alpha2 must still resolve to the package-level v1alpha2 GVK aliases")
	}
	if got := V1alpha3.AgentTemplateGVK().String(); got != "kagent.dev/v1alpha3, Kind=AgentTemplate" {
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
	sel, _, _ := unstructured.NestedStringMap(u.Object, "spec", "allowedAgentTemplates", "selector", "matchLabels")
	if sel[AgentLabelKey] != "coding-helper" {
		t.Errorf("selector = %v, want the template's own label", sel)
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

func TestAgentTemplateReadyFor(t *testing.T) {
	entry := func(harnessName string, conds ...map[string]any) map[string]any {
		cs := make([]any, len(conds))
		for i, c := range conds {
			cs[i] = c
		}
		return map[string]any{"harness": harnessName, "desiredRevision": "abc", "latestSuccessfulRevision": "abc", "conditions": cs}
	}
	cond := func(typ, status, reason, msg string) map[string]any {
		return map[string]any{"type": typ, "status": status, "reason": reason, "message": msg}
	}
	tmpl := func(entries ...map[string]any) *unstructured.Unstructured {
		es := make([]any, len(entries))
		for i, e := range entries {
			es[i] = e
		}
		u := &unstructured.Unstructured{Object: map[string]any{}}
		_ = unstructured.SetNestedSlice(u.Object, es, "status", "harnesses")
		return u
	}

	ready, rev, msg := AgentTemplateReadyFor(tmpl(), "h")
	if ready || !strings.Contains(msg, "not admitted") {
		t.Errorf("no entry: %v %q %q", ready, rev, msg)
	}
	ready, rev, msg = AgentTemplateReadyFor(tmpl(entry("other", cond("Ready", "True", "Ready", ""))), "h")
	if ready || !strings.Contains(msg, "not admitted") {
		t.Errorf("wrong harness: %v %q %q", ready, rev, msg)
	}
	ready, _, msg = AgentTemplateReadyFor(tmpl(entry("h",
		cond("Accepted", "True", "Accepted", ""), cond("Ready", "False", "ActorTemplatePending", "waiting for the ActorTemplate golden snapshot"))), "h")
	if ready || !strings.HasPrefix(msg, "ActorTemplatePending: ") {
		t.Errorf("pending: %v %q", ready, msg)
	}
	ready, _, msg = AgentTemplateReadyFor(tmpl(entry("h",
		cond("Accepted", "True", "Accepted", ""), cond("ResolvedRefs", "False", "WorkerPoolNotFound", "pool x"))), "h")
	if ready || !strings.Contains(msg, "WorkerPoolNotFound") {
		t.Errorf("resolvedrefs failure: %v %q", ready, msg)
	}
	ready, rev, _ = AgentTemplateReadyFor(tmpl(entry("h", cond("Accepted", "True", "Accepted", ""), cond("Ready", "True", "Ready", "ok"))), "h")
	if !ready || rev != "abc" {
		t.Errorf("ready: %v %q", ready, rev)
	}
}

func TestBuildBYOHarness(t *testing.T) {
	const image = "localhost:5001/harness-langgraph@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	ma := testAgent("coding-helper")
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
		map[string]any{"name": harness.A2AURLEnvVar, "value": "http://gw.agentidp-system/a2a/ns/coding-helper/"}}
	if !reflect.DeepEqual(env, want) {
		t.Errorf("env = %v", env)
	}
	pool, _, _ := unstructured.NestedString(u.Object, "spec", "substrate", "workerPoolRef", "name")
	sel, _, _ := unstructured.NestedStringMap(u.Object, "spec", "allowedAgentTemplates", "selector", "matchLabels")
	if pool != "kagent-default" || sel[AgentLabelKey] != "coding-helper" {
		t.Errorf("workerPoolRef %q selector %v", pool, sel)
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
