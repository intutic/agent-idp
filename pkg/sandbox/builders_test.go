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

package sandbox

import (
	"reflect"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/harness"
)

func testAgent() *platformv1beta1.ManagedAgent {
	return &platformv1beta1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "coding-helper", Namespace: "default"},
		Spec: platformv1beta1.ManagedAgentSpec{
			Harness: platformv1beta1.HarnessSpec{
				Type:          platformv1beta1.HarnessTypeCustom,
				Image:         "ghcr.io/intutic/harness-echo:dev",
				SystemMessage: "You are a helpful assistant.",
			},
			Model: platformv1beta1.ModelSpec{Model: "mockllm"},
			Sandbox: platformv1beta1.SandboxSpec{
				Enabled: ptr.To(true),
				Runtime: "gvisor",
			},
		},
	}
}

func TestBuildClaim(t *testing.T) {
	ma := testAgent()

	if _, err := BuildClaim(ma, ""); err == nil {
		t.Fatal("expected an error for an empty warmPoolName")
	}

	u, err := BuildClaim(ma, "pool-standard")
	if err != nil {
		t.Fatalf("BuildClaim: %v", err)
	}
	if got, want := u.GetName(), "coding-helper-sandbox"; got != want {
		t.Errorf("name = %q, want %q", got, want)
	}
	if got := u.GroupVersionKind(); got != SandboxClaimGVK {
		t.Errorf("GVK = %v, want %v", got, SandboxClaimGVK)
	}
	name, _, _ := unstructured.NestedString(u.Object, "spec", "warmPoolRef", "name")
	if name != "pool-standard" {
		t.Errorf("warmPoolRef.name = %q, want pool-standard", name)
	}
	if _, found, _ := unstructured.NestedMap(u.Object, "spec", "env"); found {
		t.Error("spec.env must never be set by BuildClaim (forces cold-start on every warm-pool claim)")
	}
	if _, found, _ := unstructured.NestedMap(u.Object, "spec", "lifecycle"); found {
		t.Error("spec.lifecycle must never be set by BuildClaim (owned by a separate TTL-patch field manager)")
	}
	if _, found, _ := unstructured.NestedMap(u.Object, "spec", "additionalPodMetadata"); found {
		t.Error("spec.additionalPodMetadata must never be set by BuildClaim " +
			"(agent-sandbox rejects our label domain by default — see BuildClaim's doc)")
	}
	if got := u.GetLabels()[platformv1beta1.LabelAgent]; got != ma.Name {
		t.Errorf("object label %s = %q, want %q", platformv1beta1.LabelAgent, got, ma.Name)
	}
}

func TestBuildSandboxTemplate(t *testing.T) {
	ma := testAgent()
	const modelBaseURL = "http://mockllm:8000/v1"

	if _, err := BuildSandboxTemplate(ma, harness.Container{}, modelBaseURL, ma.Spec.Model.Model,
		"default", "kagent", "agentidp-system", nil, nil, "", nil); err == nil {
		t.Fatal("expected an error for an empty image")
	}

	u, err := BuildSandboxTemplate(ma, harness.Resolve(ma.Spec.Harness, nil), modelBaseURL, ma.Spec.Model.Model, "default", "kagent", "agentidp-system", nil, nil,
		"http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/default/coding-helper/", nil)
	if err != nil {
		t.Fatalf("BuildSandboxTemplate: %v", err)
	}
	if got, want := u.GetName(), "coding-helper-sandbox-template"; got != want {
		t.Errorf("name = %q, want %q", got, want)
	}

	containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "containers")
	if len(containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(containers))
	}
	container, _ := containers[0].(map[string]any)
	if container["image"] != ma.Spec.Harness.Image {
		t.Errorf("container image = %v, want %v", container["image"], ma.Spec.Harness.Image)
	}
	env, _ := container["env"].([]any)
	if len(env) == 0 {
		t.Error("expected the harness env contract to be baked into the container")
	}
	var sawA2AURL bool
	for _, e := range env {
		entry, _ := e.(map[string]any)
		if entry["name"] == "AGENTIDP_A2A_URL" {
			sawA2AURL = true
			if entry["value"] != "http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/default/coding-helper/" {
				t.Errorf("AGENTIDP_A2A_URL = %v", entry["value"])
			}
		}
	}
	if !sawA2AURL {
		t.Error("missing AGENTIDP_A2A_URL entry when a2aURL is set")
	}

	automount, _, _ := unstructured.NestedBool(u.Object, "spec", "podTemplate", "spec", "automountServiceAccountToken")
	if automount {
		t.Error("automountServiceAccountToken must be false")
	}
	if nonRoot, _, _ := unstructured.NestedBool(u.Object, "spec", "podTemplate", "spec", "securityContext", "runAsNonRoot"); !nonRoot {
		t.Error("runAsNonRoot must be true (ARC-19)")
	}

	runtimeClass, found, _ := unstructured.NestedString(u.Object, "spec", "podTemplate", "spec", "runtimeClassName")
	if !found || runtimeClass != "gvisor" {
		t.Errorf("runtimeClassName = %q (found=%v), want gvisor", runtimeClass, found)
	}

	np, found, _ := unstructured.NestedMap(u.Object, "spec", "networkPolicy")
	if !found || len(np) == 0 {
		t.Error("expected a non-empty networkPolicy")
	}
}

// The requests are the harness container's: a sidecar has its own.
func TestBuildSandboxTemplateResources(t *testing.T) {
	ma := testAgent()
	resources := func() map[string]any {
		t.Helper()
		u, err := BuildSandboxTemplate(ma, harness.Resolve(ma.Spec.Harness, nil), "http://mockllm:8000/v1", ma.Spec.Model.Model,
			"default", "kagent", "agentidp-system", nil, nil, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "containers")
		got, _ := containers[0].(map[string]any)["resources"].(map[string]any)
		return got
	}
	if got := resources(); got != nil {
		t.Errorf("resources = %v, want none", got)
	}
	ma.Spec.Sandbox.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
	}
	want := map[string]any{"requests": map[string]any{"cpu": "250m"}, "limits": map[string]any{"memory": "1Gi"}}
	if got := resources(); !reflect.DeepEqual(got, want) {
		t.Errorf("resources = %v, want %v", got, want)
	}
}

// A class whose container speaks another protocol gets its bridge beside it: the same platform
// env and workspace, and ARC_PORT, the port it serves the contract on.
func TestBuildSandboxTemplateAddsTheBridge(t *testing.T) {
	ma := testAgent()
	hc := harness.Resolve(ma.Spec.Harness, nil)
	hc.Port = 8081
	hc.Bridge = &harness.Container{Image: "ghcr.io/x/bridge:1", Args: []string{"--upstream", "http://127.0.0.1:8080"}, Port: 8081}
	u, err := BuildSandboxTemplate(ma, hc, "http://mockllm:8000/v1", ma.Spec.Model.Model, "default", "kagent", "agentidp-system", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("BuildSandboxTemplate: %v", err)
	}
	containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "containers")
	if len(containers) != 2 {
		t.Fatalf("containers = %d, want the harness and its bridge", len(containers))
	}
	bridge, _ := containers[1].(map[string]any)
	if bridge["name"] != bridgeContainerName || bridge["image"] != "ghcr.io/x/bridge:1" {
		t.Errorf("bridge container = %v", bridge)
	}
	env := map[string]any{}
	for _, e := range bridge["env"].([]any) {
		entry := e.(map[string]any)
		env[entry["name"].(string)] = entry["value"]
	}
	if env["ARC_PORT"] != "8081" || env["AGENTIDP_MODEL_BASE_URL"] != "http://mockllm:8000/v1" {
		t.Errorf("bridge env = %v, want the platform's env and ARC_PORT=8081", env)
	}
	if caps, _, _ := unstructured.NestedStringSlice(bridge, "securityContext", "capabilities", "drop"); !slices.Equal(caps, []string{"ALL"}) {
		t.Errorf("the bridge drops every capability too (ARC-19), got %v", caps)
	}
}

func TestBuildSandboxTemplateOmitsRuntimeClassForRunc(t *testing.T) {
	ma := testAgent()
	ma.Spec.Sandbox.Runtime = "runc"

	u, err := BuildSandboxTemplate(ma, harness.Resolve(ma.Spec.Harness, nil), "", ma.Spec.Model.Model, "default", "kagent", "agentidp-system", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("BuildSandboxTemplate: %v", err)
	}
	if _, found, _ := unstructured.NestedString(u.Object, "spec", "podTemplate", "spec", "runtimeClassName"); found {
		t.Error("runtimeClassName must be omitted for runc (cluster default)")
	}
}

func TestBuildSandboxTemplate_WithGuardian(t *testing.T) {
	ma := testAgent()
	guardian := &GuardianOptions{
		Container:                corev1.Container{Name: "guardian", Image: "ghcr.io/intutic/guardian:dev"},
		UpstreamBaseURL:          "http://litellm.agentidp-system.svc.cluster.local:4000/v1",
		UpstreamAPIKeySecretName: "ma-default-coding-helper",
		ConfigMapName:            "coding-helper-guardian-config",
	}

	u, err := BuildSandboxTemplate(ma, harness.Resolve(ma.Spec.Harness, nil), "http://localhost:4000/v1", ma.Spec.Model.Model,
		"default", "kagent", "agentidp-system", guardian, nil, "", nil)
	if err != nil {
		t.Fatalf("BuildSandboxTemplate: %v", err)
	}

	containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "containers")
	if len(containers) != 2 {
		t.Fatalf("containers = %d, want 2 (harness + guardian)", len(containers))
	}
	guardianContainer, _ := containers[1].(map[string]any)
	if guardianContainer["name"] != "guardian" {
		t.Errorf("second container name = %v, want guardian", guardianContainer["name"])
	}
	env, _ := guardianContainer["env"].([]any)
	var sawUpstreamURL, sawUpstreamKey bool
	for _, e := range env {
		entry, _ := e.(map[string]any)
		switch entry["name"] {
		case "GUARDIAN_UPSTREAM_BASE_URL":
			sawUpstreamURL = entry["value"] == guardian.UpstreamBaseURL
		case "GUARDIAN_UPSTREAM_API_KEY":
			valueFrom, _ := entry["valueFrom"].(map[string]any)
			secretKeyRef, _ := valueFrom["secretKeyRef"].(map[string]any)
			sawUpstreamKey = secretKeyRef["name"] == guardian.UpstreamAPIKeySecretName
		}
	}
	if !sawUpstreamURL {
		t.Error("expected GUARDIAN_UPSTREAM_BASE_URL to be set to the real upstream URL")
	}
	if !sawUpstreamKey {
		t.Error("expected GUARDIAN_UPSTREAM_API_KEY to reference the virtual-key secret")
	}

	volumes, _, _ := unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "volumes")
	foundConfigVolume := false
	for _, v := range volumes {
		vol, _ := v.(map[string]any)
		configMap, _ := vol["configMap"].(map[string]any)
		if configMap["name"] == guardian.ConfigMapName {
			foundConfigVolume = true
		}
	}
	if !foundConfigVolume {
		t.Error("expected a ConfigMap volume referencing guardian.ConfigMapName")
	}

	harnessContainer, _ := containers[0].(map[string]any)
	harnessEnv, _ := harnessContainer["env"].([]any)
	for _, e := range harnessEnv {
		entry, _ := e.(map[string]any)
		if entry["name"] == "AGENTIDP_MODEL_BASE_URL" && entry["value"] != "http://localhost:4000/v1" {
			t.Errorf("harness AGENTIDP_MODEL_BASE_URL = %v, want the guardian-local URL", entry["value"])
		}
	}

	// M18/D15: the approvals NetworkPolicy selects on this exact pod-level label (across
	// ALL namespaces, since guardian sidecars live in arbitrary tenant namespaces) — see
	// this block's own doc comment in builders.go.
	podLabels, _, _ := unstructured.NestedStringMap(u.Object, "spec", "podTemplate", "metadata", "labels")
	if podLabels[platformv1beta1.LabelInjectGuardian] != "true" {
		t.Errorf("podTemplate.metadata.labels[%q] = %q, want %q",
			platformv1beta1.LabelInjectGuardian, podLabels[platformv1beta1.LabelInjectGuardian], "true")
	}

	// This test's own GuardianOptions leaves ApprovalsAPIURL unset — confirms the M18 env
	// vars are genuinely OPTIONAL, not just empty-valued.
	for _, name := range []string{"GUARDIAN_APPROVALS_API_URL", "GUARDIAN_NAMESPACE", "GUARDIAN_AGENT_NAME"} {
		for _, e := range env {
			entry, _ := e.(map[string]any)
			if entry["name"] == name {
				t.Errorf("unexpected env var %s present when ApprovalsAPIURL is unset", name)
			}
		}
	}
}

// Provider intutic-proxy: Intutic's proxy beside the guardian, which forwards to it on localhost;
// it forwards to the real upstream, its SOPs and home mounted.
func TestBuildSandboxTemplate_WithGuardianBehindTheIntuticProxy(t *testing.T) {
	ma := testAgent()
	upstream := "http://litellm.agentidp-system.svc.cluster.local:4000"
	ip := &intuticshim.IntuticProxy{ProxyImage: "ghcr.io/intutic/intutic-proxy:dev"}
	guardian := &GuardianOptions{
		Container:                corev1.Container{Name: "guardian", Image: "ghcr.io/intutic/guardian:dev"},
		UpstreamBaseURL:          upstream,
		UpstreamAPIKeySecretName: "ma-default-coding-helper",
		ConfigMapName:            "coding-helper-guardian-config",
		Intutic:                  &IntuticOptions{Container: ip.RenderProxyContainer(intuticshim.IntuticRelayURL), SOPsConfigMap: "team-sops"},
	}
	u, err := BuildSandboxTemplate(ma, harness.Resolve(ma.Spec.Harness, nil), "http://localhost:4000/v1", ma.Spec.Model.Model,
		"default", "kagent", "agentidp-system", guardian, nil, "", nil)
	if err != nil {
		t.Fatalf("BuildSandboxTemplate: %v", err)
	}
	containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "containers")
	envOf := func(c any) map[string]string {
		out := map[string]string{}
		for _, e := range c.(map[string]any)["env"].([]any) {
			entry := e.(map[string]any)
			if v, ok := entry["value"].(string); ok {
				out[entry["name"].(string)] = v
			}
		}
		return out
	}
	if len(containers) != 3 || containers[2].(map[string]any)["name"] != intuticshim.IntuticProxyContainerName {
		t.Fatalf("containers = %d, want harness, guardian and the Intutic proxy", len(containers))
	}
	if got := envOf(containers[1])["GUARDIAN_UPSTREAM_BASE_URL"]; got != intuticshim.IntuticProxyURL {
		t.Errorf("the guardian forwards to %s, want the Intutic proxy at %s", got, intuticshim.IntuticProxyURL)
	}
	// The Intutic proxy forwards to the guardian's relay, which forwards to the router.
	if got := envOf(containers[2])["UPSTREAM_URL"]; got != intuticshim.IntuticRelayURL {
		t.Errorf("the Intutic proxy forwards to %s, want the guardian's relay at %s", got, intuticshim.IntuticRelayURL)
	}
	if got := envOf(containers[1])["GUARDIAN_INTUTIC_RELAY_UPSTREAM_URL"]; got != upstream {
		t.Errorf("the guardian's relay forwards to %s, want %s", got, upstream)
	}
	volumes, _, _ := unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "volumes")
	var sops, home bool
	for _, v := range volumes {
		vol := v.(map[string]any)
		switch vol["name"] {
		case intuticshim.IntuticSOPsVolumeName:
			cm, _ := vol["configMap"].(map[string]any)
			sops = cm["name"] == "team-sops"
		case intuticshim.IntuticHomeVolumeName:
			_, home = vol["emptyDir"].(map[string]any)
		}
	}
	if !sops || !home {
		t.Errorf("volumes %v: want the SOPs ConfigMap and the proxy's home", volumes)
	}
}

func TestBuildSandboxTemplate_WithGuardian_ApprovalsAPI(t *testing.T) {
	ma := testAgent()
	guardian := &GuardianOptions{
		Container:                corev1.Container{Name: "guardian", Image: "ghcr.io/intutic/guardian:dev"},
		UpstreamBaseURL:          "http://litellm.agentidp-system.svc.cluster.local:4000/v1",
		UpstreamAPIKeySecretName: "ma-default-coding-helper",
		ConfigMapName:            "coding-helper-guardian-config",
		Namespace:                "default",
		AgentName:                ma.Name,
		ApprovalsAPIURL:          "http://agentidp-approvals-api.agentidp-system.svc.cluster.local:8090",
	}

	u, err := BuildSandboxTemplate(ma, harness.Resolve(ma.Spec.Harness, nil), "http://localhost:4000/v1", ma.Spec.Model.Model,
		"default", "kagent", "agentidp-system", guardian, nil, "", nil)
	if err != nil {
		t.Fatalf("BuildSandboxTemplate: %v", err)
	}

	containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "containers")
	guardianContainer, _ := containers[1].(map[string]any)
	env, _ := guardianContainer["env"].([]any)

	want := map[string]string{
		"GUARDIAN_APPROVALS_API_URL": guardian.ApprovalsAPIURL,
		"GUARDIAN_NAMESPACE":         guardian.Namespace,
		"GUARDIAN_AGENT_NAME":        guardian.AgentName,
	}
	got := map[string]string{}
	for _, e := range env {
		entry, _ := e.(map[string]any)
		if name, ok := entry["name"].(string); ok {
			if value, ok := entry["value"].(string); ok {
				got[name] = value
			}
		}
	}
	for name, wantValue := range want {
		if got[name] != wantValue {
			t.Errorf("env %s = %q, want %q", name, got[name], wantValue)
		}
	}
}

func TestBuildSandboxTemplate_WithoutGuardian_NoPodLabel(t *testing.T) {
	ma := testAgent()
	u, err := BuildSandboxTemplate(ma, harness.Resolve(ma.Spec.Harness, nil), "http://litellm.agentidp-system.svc.cluster.local:4000/v1", ma.Spec.Model.Model,
		"default", "kagent", "agentidp-system", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("BuildSandboxTemplate: %v", err)
	}
	_, found, _ := unstructured.NestedMap(u.Object, "spec", "podTemplate", "metadata")
	if found {
		t.Error("expected no podTemplate.metadata at all when guardian is nil")
	}
}

func TestBuildWarmPool(t *testing.T) {
	ma := testAgent()
	u, err := BuildWarmPool(ma)
	if err != nil {
		t.Fatalf("BuildWarmPool: %v", err)
	}
	if got, want := u.GetName(), "coding-helper-sandbox-pool"; got != want {
		t.Errorf("name = %q, want %q", got, want)
	}
	replicas, _, _ := unstructured.NestedInt64(u.Object, "spec", "replicas")
	if replicas != 0 {
		t.Errorf("replicas = %d, want 0", replicas)
	}
	templateRef, _, _ := unstructured.NestedString(u.Object, "spec", "sandboxTemplateRef", "name")
	if templateRef != TemplateName(ma) {
		t.Errorf("sandboxTemplateRef.name = %q, want %q", templateRef, TemplateName(ma))
	}
	strategy, _, _ := unstructured.NestedString(u.Object, "spec", "updateStrategy", "type")
	if strategy != "Recreate" {
		t.Errorf("updateStrategy.type = %q, want Recreate", strategy)
	}
}

func TestClaimReady(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	if ready, _ := ClaimReady(u); ready {
		t.Error("expected not-ready with no conditions at all")
	}

	setCondition(u, "Ready", metav1.ConditionFalse)
	if ready, msg := ClaimReady(u); ready || msg == "" {
		t.Errorf("expected not-ready with a message, got ready=%v msg=%q", ready, msg)
	}

	setCondition(u, "Ready", metav1.ConditionTrue)
	if ready, _ := ClaimReady(u); !ready {
		t.Error("expected ready once the condition is True")
	}
}

func TestClaimSandboxNameAndServiceFQDN(t *testing.T) {
	claim := &unstructured.Unstructured{Object: map[string]any{}}
	if _, ok := ClaimSandboxName(claim); ok {
		t.Error("expected not-found on an empty claim")
	}
	err := unstructured.SetNestedField(claim.Object, "coding-helper-sandbox-abc123", "status", "sandbox", "name")
	if err != nil {
		t.Fatal(err)
	}
	name, ok := ClaimSandboxName(claim)
	if !ok || name != "coding-helper-sandbox-abc123" {
		t.Errorf("ClaimSandboxName = %q, %v", name, ok)
	}

	sb := &unstructured.Unstructured{Object: map[string]any{}}
	if _, ok := SandboxServiceFQDN(sb); ok {
		t.Error("expected not-found on an empty Sandbox")
	}
	const fqdnValue = "coding-helper-sandbox-abc123.default.svc.cluster.local"
	if err := unstructured.SetNestedField(sb.Object, fqdnValue, "status", "serviceFQDN"); err != nil {
		t.Fatal(err)
	}
	fqdn, ok := SandboxServiceFQDN(sb)
	if !ok || fqdn != fqdnValue {
		t.Errorf("SandboxServiceFQDN = %q, %v", fqdn, ok)
	}
}

func TestBuildTTLPatch(t *testing.T) {
	ma := testAgent()
	when := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)

	u, err := BuildTTLPatch(ma, when)
	if err != nil {
		t.Fatalf("BuildTTLPatch: %v", err)
	}
	if got, want := u.GetName(), ClaimName(ma); got != want {
		t.Errorf("name = %q, want %q", got, want)
	}
	shutdownTime, _, _ := unstructured.NestedString(u.Object, "spec", "lifecycle", "shutdownTime")
	if shutdownTime != "2026-08-16T12:00:00Z" {
		t.Errorf("shutdownTime = %q", shutdownTime)
	}
	shutdownPolicy, _, _ := unstructured.NestedString(u.Object, "spec", "lifecycle", "shutdownPolicy")
	if shutdownPolicy != "Delete" {
		t.Errorf("shutdownPolicy = %q, want Delete", shutdownPolicy)
	}
}

func setCondition(u *unstructured.Unstructured, condType string, status metav1.ConditionStatus) {
	_ = unstructured.SetNestedSlice(u.Object, []any{
		map[string]any{
			jsonKeyType:   condType,
			jsonKeyStatus: string(status),
			"reason":      "Test",
			"message":     "set by test",
		},
	}, "status", "conditions")
}

func TestBuildSessionClaimAndNamedTTLPatch(t *testing.T) {
	ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Name: "planner", Namespace: "team-a"},
		Spec: platformv1beta1.ManagedAgentSpec{Sandbox: platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Scope: platformv1beta1.SandboxScopeSession}}}
	session := &platformv1beta1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: "planner-session-abc123", Namespace: "team-a"}}

	claim, err := BuildSessionClaim(session, ma, WarmPoolName(ma))
	if err != nil {
		t.Fatal(err)
	}
	if claim.GetName() != "planner-session-abc123-sandbox" || claim.GetNamespace() != "team-a" {
		t.Errorf("identity = %s/%s", claim.GetNamespace(), claim.GetName())
	}
	if claim.GetLabels()[platformv1beta1.LabelAgent] != "planner" || claim.GetLabels()[platformv1beta1.LabelSession] != "planner-session-abc123" {
		t.Errorf("labels = %v, want both the agent and the session", claim.GetLabels())
	}
	pool, _, _ := unstructured.NestedString(claim.Object, "spec", "warmPoolRef", "name")
	if pool != "planner-sandbox-pool" {
		t.Errorf("warmPoolRef = %q", pool)
	}
	if _, found, _ := unstructured.NestedMap(claim.Object, "spec", "lifecycle"); found {
		t.Error("BuildSessionClaim must not set lifecycle (TTL is patched under its own field manager)")
	}

	// BuildClaim is unchanged by the refactor: same name, same single label.
	agentClaim, err := BuildClaim(ma, "pool-standard")
	if err != nil {
		t.Fatal(err)
	}
	if agentClaim.GetName() != "planner-sandbox" || len(agentClaim.GetLabels()) != 1 {
		t.Errorf("BuildClaim = %s labels %v", agentClaim.GetName(), agentClaim.GetLabels())
	}

	at := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	patch, err := BuildNamedTTLPatch("team-a", SessionClaimName(session), at)
	if err != nil {
		t.Fatal(err)
	}
	if patch.GetName() != "planner-session-abc123-sandbox" {
		t.Errorf("patch name = %q", patch.GetName())
	}
	got, found, err := ClaimShutdownTime(patch)
	if err != nil || !found || !got.Equal(at) {
		t.Errorf("ClaimShutdownTime = %v %v %v, want %v", got, found, err, at)
	}
	if _, found, _ := ClaimShutdownTime(claim); found {
		t.Error("a claim without lifecycle must report no shutdownTime")
	}
}

func TestBuildWarmPool_WarmReplicas(t *testing.T) {
	ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Name: "planner", Namespace: "team-a"},
		Spec: platformv1beta1.ManagedAgentSpec{Sandbox: platformv1beta1.SandboxSpec{Enabled: ptr.To(true), WarmReplicas: 3}}}
	pool, err := BuildWarmPool(ma)
	if err != nil {
		t.Fatal(err)
	}
	if replicas, _, _ := unstructured.NestedInt64(pool.Object, "spec", "replicas"); replicas != 3 {
		t.Errorf("replicas = %d, want 3 from sandbox.warmReplicas", replicas)
	}
}

func TestBuildSandboxTemplate_GuardianEgressProxyEnv(t *testing.T) {
	ma := testAgent()
	guardian := &GuardianOptions{
		Container:                (&intuticshim.Intutic{}).RenderSidecar(platformv1beta1.GuardrailPolicy{}),
		UpstreamBaseURL:          "http://litellm:4000",
		UpstreamAPIKeySecretName: "key",
		ConfigMapName:            "cfg",
		EgressProxyURL:           "http://" + ma.Name + "-guardian.default.svc.cluster.local:4001",
	}
	u, err := BuildSandboxTemplate(ma, harness.Resolve(ma.Spec.Harness, nil), "http://localhost:4000/v1", ma.Spec.Model.Model,
		"default", "kagent", "agentidp-system", guardian, nil, "", nil)
	if err != nil {
		t.Fatalf("BuildSandboxTemplate: %v", err)
	}
	containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "containers")
	env, _, _ := unstructured.NestedSlice(containers[0].(map[string]any), "env")
	names := make([]string, 0, len(env))
	for _, e := range env {
		names = append(names, e.(map[string]any)["name"].(string))
	}
	for _, want := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"} {
		if !slices.Contains(names, want) {
			t.Errorf("harness env must carry %s when the policy asks for egress: %v", want, names)
		}
	}
	egress, _, _ := unstructured.NestedSlice(u.Object, "spec", "networkPolicy", "egress")
	last := egress[len(egress)-1].(map[string]any)
	to := last["to"].([]any)[0].(map[string]any)
	if to["podSelector"] == nil {
		t.Errorf("the embedded policy must admit egress to the namespace's guardian pods: %+v", last)
	}
}

func TestBuildSandboxTemplate_Workspace(t *testing.T) {
	ma := testAgent()
	class := "fast"
	ma.Spec.Sandbox.Workspace = &platformv1beta1.SandboxWorkspace{Size: resource.MustParse("2Gi"), StorageClassName: &class}
	build := func() *unstructured.Unstructured {
		u, err := BuildSandboxTemplate(ma, harness.Resolve(ma.Spec.Harness, nil), "http://mockllm:8000/v1", ma.Spec.Model.Model,
			"default", "kagent", "agentidp-system", nil, nil, "", nil)
		if err != nil {
			t.Fatalf("BuildSandboxTemplate: %v", err)
		}
		return u
	}

	u := build()
	vcts, _, _ := unstructured.NestedSlice(u.Object, "spec", "volumeClaimTemplates")
	if len(vcts) != 1 {
		t.Fatalf("volumeClaimTemplates = %v, want one", vcts)
	}
	vct := vcts[0].(map[string]any)
	if name, _, _ := unstructured.NestedString(vct, "metadata", "name"); name != WorkspaceVolumeName {
		t.Errorf("claim template name = %q, want %q", name, WorkspaceVolumeName)
	}
	if storage, _, _ := unstructured.NestedString(vct, "spec", "resources", "requests", "storage"); storage != "2Gi" {
		t.Errorf("storage = %q, want 2Gi", storage)
	}
	if sc, _, _ := unstructured.NestedString(vct, "spec", "storageClassName"); sc != "fast" {
		t.Errorf("storageClassName = %q, want fast", sc)
	}
	containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "containers")
	mounts, _, _ := unstructured.NestedSlice(containers[0].(map[string]any), "volumeMounts")
	if len(mounts) != 1 {
		t.Fatalf("volumeMounts = %v, want the workspace mount", mounts)
	}
	mount := mounts[0].(map[string]any)
	if mount["name"] != WorkspaceVolumeName || mount["mountPath"] != DefaultWorkspaceMountPath {
		t.Errorf("mount = %v, want %s at %s", mount, WorkspaceVolumeName, DefaultWorkspaceMountPath)
	}

	ma.Spec.Sandbox.Workspace.MountPath = "/srv/work"
	u = build()
	containers, _, _ = unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "containers")
	mounts, _, _ = unstructured.NestedSlice(containers[0].(map[string]any), "volumeMounts")
	if mounts[0].(map[string]any)["mountPath"] != "/srv/work" {
		t.Errorf("mountPath = %v, want /srv/work", mounts[0])
	}

	ma.Spec.Sandbox.Workspace = nil
	u = build()
	if _, found, _ := unstructured.NestedSlice(u.Object, "spec", "volumeClaimTemplates"); found {
		t.Error("no workspace must render no volumeClaimTemplates")
	}
}

func TestSandboxOperatingModeAndSuspension(t *testing.T) {
	u := BuildOperatingModePatch("ns", "agent-sandbox", OperatingModeSuspended)
	if u.GetKind() != "Sandbox" || u.GetName() != "agent-sandbox" || u.GetNamespace() != "ns" {
		t.Fatalf("patch identity = %s/%s %s", u.GetNamespace(), u.GetName(), u.GetKind())
	}
	if SandboxOperatingMode(u) != OperatingModeSuspended {
		t.Errorf("operatingMode = %q, want Suspended", SandboxOperatingMode(u))
	}
	if SandboxOperatingMode(&unstructured.Unstructured{Object: map[string]any{}}) != OperatingModeRunning {
		t.Error("an unset operatingMode must read as Running, the API default")
	}
	if _, ok := SandboxSuspendedSince(u); ok {
		t.Error("no Suspended condition must read as not settled")
	}
	_ = unstructured.SetNestedSlice(u.Object, []any{
		map[string]any{"type": "Ready", "status": "False", "lastTransitionTime": "2026-09-25T21:07:09Z"},
		map[string]any{"type": "Suspended", "status": "True", "lastTransitionTime": "2026-09-25T21:07:09Z"},
	}, "status", "conditions")
	since, ok := SandboxSuspendedSince(u)
	if !ok || since.UTC().Format(time.RFC3339) != "2026-09-25T21:07:09Z" {
		t.Errorf("SandboxSuspendedSince = %v %v", since, ok)
	}
}

func TestBuildSandboxTemplate_HarnessContainer(t *testing.T) {
	ma := testAgent()
	ma.Spec.Harness.Command = []string{"/bin/harness"}
	ma.Spec.Harness.Args = []string{"--port", "8080"}
	ma.Spec.Harness.Env = []platformv1beta1.HarnessEnvVar{
		{Name: "LOG_LEVEL", Value: "debug"},
		{Name: "API_TOKEN", ValueFrom: &platformv1beta1.HarnessEnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Key: "token"}}},
	}
	ma.Spec.Sandbox.Workspace = &platformv1beta1.SandboxWorkspace{Size: resource.MustParse("1Gi"), MountPath: "/work"}

	u, err := BuildSandboxTemplate(ma, harness.Resolve(ma.Spec.Harness, nil), "http://mockllm:8000/v1", ma.Spec.Model.Model,
		"default", "kagent", "agentidp-system", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("BuildSandboxTemplate: %v", err)
	}
	containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "containers")
	c := containers[0].(map[string]any)
	if got := c["command"]; !slices.Equal(anyStrings(got), []string{"/bin/harness"}) {
		t.Errorf("command = %v", got)
	}
	if got := c["args"]; !slices.Equal(anyStrings(got), []string{"--port", "8080"}) {
		t.Errorf("args = %v", got)
	}
	env := map[string]map[string]any{}
	for _, e := range c["env"].([]any) {
		m := e.(map[string]any)
		env[m["name"].(string)] = m
	}
	if env["LOG_LEVEL"]["value"] != "debug" {
		t.Errorf("LOG_LEVEL = %v", env["LOG_LEVEL"])
	}
	if _, ok := env["API_TOKEN"]["valueFrom"]; !ok {
		t.Errorf("API_TOKEN lost its secretKeyRef: %v", env["API_TOKEN"])
	}
	if env["AGENTIDP_WORKSPACE"]["value"] != "/work" {
		t.Errorf("AGENTIDP_WORKSPACE = %v, want the workspace mountPath", env["AGENTIDP_WORKSPACE"])
	}
	if env["AGENTIDP_MODEL_NAME"] == nil {
		t.Error("the platform's own env must still be set")
	}

	plain, err := BuildSandboxTemplate(testAgent(), harness.Container{Image: "img:1"}, "http://mockllm:8000/v1", "m",
		"default", "kagent", "agentidp-system", nil, nil, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	containers, _, _ = unstructured.NestedSlice(plain.Object, "spec", "podTemplate", "spec", "containers")
	for _, k := range []string{"command", "args"} {
		if _, set := containers[0].(map[string]any)[k]; set {
			t.Errorf("%s set without spec.harness.%s: the image's own must stand", k, k)
		}
	}
}

func TestHarnessImage(t *testing.T) {
	template := func(containers ...map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{}}
		list := make([]any, len(containers))
		for i, c := range containers {
			list[i] = c
		}
		_ = unstructured.SetNestedSlice(u.Object, list, "spec", "podTemplate", "spec", "containers")
		return u
	}
	if got := HarnessImage(template(map[string]any{"name": "guardian", "image": "g:1"}, map[string]any{"name": "harness", "image": "h:1"})); got != "h:1" {
		t.Errorf("named harness container: %q", got)
	}
	if got := HarnessImage(template(map[string]any{"name": "main", "image": "m:1"})); got != "m:1" {
		t.Errorf("first container when none is named harness: %q", got)
	}
	if got := HarnessImage(template()); got != "" {
		t.Errorf("no containers: %q", got)
	}
}

func anyStrings(v any) []string {
	in := v.([]any)
	out := make([]string, 0, len(in))
	for _, e := range in {
		out = append(out, e.(string))
	}
	return out
}

// intutic.toolGates: the gates' sidecar beside the harness, which is told where to ask them and
// mounts their volume read-only; the SOPs come once, whether or not the Intutic proxy is there
// (a vendor-hosted agent's pod has no guardian sidecar and no proxy, only the gates).
func TestBuildSandboxTemplate_WithIntuticGates(t *testing.T) {
	ip := &intuticshim.IntuticProxy{ProxyImage: "ghcr.io/intutic/intutic-proxy:dev", GatesImage: "ghcr.io/intutic/intutic-gates:dev"}
	for _, tc := range []struct {
		name   string
		opts   *GuardianOptions
		gates  int // the gates container's index
		volume int // how many intutic-sops volumes the pod should have
	}{
		{"beside the guardian and the proxy", &GuardianOptions{
			Container: corev1.Container{Name: "guardian"}, UpstreamBaseURL: "http://litellm:4000", ConfigMapName: "g",
			Intutic: &IntuticOptions{Container: ip.RenderProxyContainer(intuticshim.IntuticRelayURL), SOPsConfigMap: "team-sops"},
			Gates:   &IntuticGatesOptions{Container: ip.RenderGatesContainer("http://127.0.0.1:4000"), SOPsConfigMap: "team-sops"},
		}, 3, 1},
		{"a vendor-hosted agent's", &GuardianOptions{
			Vendor: &VendorOptions{CACertConfigMap: "ca", CACertKey: "ca.crt"},
			Gates:  &IntuticGatesOptions{Container: ip.RenderGatesContainer("http://a-guardian.team.svc.cluster.local:4001"), SOPsConfigMap: "team-sops"},
		}, 1, 1},
	} {
		ma := testAgent()
		u, err := BuildSandboxTemplate(ma, harness.Resolve(ma.Spec.Harness, nil), "http://localhost:4000/v1", ma.Spec.Model.Model,
			"default", "kagent", "agentidp-system", tc.opts, nil, "", nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "containers")
		if len(containers) != tc.gates+1 || containers[tc.gates].(map[string]any)["name"] != intuticshim.IntuticGatesContainerName {
			t.Fatalf("%s: %d containers, want the gates at %d", tc.name, len(containers), tc.gates)
		}
		h := containers[0].(map[string]any)
		gateURL := ""
		for _, e := range h["env"].([]any) {
			if e.(map[string]any)["name"] == harness.IntuticGateURLEnvVar {
				gateURL, _ = e.(map[string]any)["value"].(string)
			}
		}
		if gateURL != intuticshim.IntuticGateURL {
			t.Errorf("%s: the harness asks %q, want the gates' %s", tc.name, gateURL, intuticshim.IntuticGateURL)
		}
		readOnly := false
		for _, m := range h["volumeMounts"].([]any) {
			if mm := m.(map[string]any); mm["name"] == intuticshim.IntuticGatesVolumeName {
				readOnly, _ = mm["readOnly"].(bool)
			}
		}
		if !readOnly {
			t.Errorf("%s: the harness must mount the gates' volume read-only: %v", tc.name, h["volumeMounts"])
		}
		volumes, _, _ := unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "volumes")
		sops := 0
		for _, v := range volumes {
			if v.(map[string]any)["name"] == intuticshim.IntuticSOPsVolumeName {
				sops++
			}
		}
		if sops != tc.volume {
			t.Errorf("%s: %d SOPs volumes, want %d", tc.name, sops, tc.volume)
		}
	}
}

// A coding CLI's own hook gate: the harness gets the hooks' environment, and writes the hook
// scripts' events directory, the one place in the gates' volume it may.
func TestBuildSandboxTemplate_WithIntuticHookGates(t *testing.T) {
	ip := &intuticshim.IntuticProxy{GatesImage: "ghcr.io/intutic/intutic-gates:dev"}
	ma := testAgent()
	opts := &GuardianOptions{Container: corev1.Container{Name: "guardian"}, UpstreamBaseURL: "http://litellm:4000", ConfigMapName: "g",
		Gates: &IntuticGatesOptions{Container: ip.RenderHookGatesContainer("http://127.0.0.1:4000", "claude-code"), Hooks: true}}
	u, err := BuildSandboxTemplate(ma, harness.Resolve(ma.Spec.Harness, nil), "http://localhost:4000/v1", ma.Spec.Model.Model,
		"default", "kagent", "agentidp-system", opts, nil, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "podTemplate", "spec", "containers")
	h := containers[0].(map[string]any)
	env := map[string]string{}
	for _, e := range h["env"].([]any) {
		if v, ok := e.(map[string]any)["value"].(string); ok {
			env[e.(map[string]any)["name"].(string)] = v
		}
	}
	if env["AGENTIDP_INTUTIC_HOOKS_HOME"] != intuticshim.IntuticGatesHomePath ||
		env["INTUTIC_SNAPSHOT_RULES"] != intuticshim.IntuticGatesHomePath+"/.intutic/hooks/policy-snapshot.rules" {
		t.Errorf("harness env = %v, want the hooks' home and snapshot", env)
	}
	writable := map[string]bool{}
	for _, m := range h["volumeMounts"].([]any) {
		mm := m.(map[string]any)
		ro, _ := mm["readOnly"].(bool)
		writable[mm["mountPath"].(string)] = !ro
	}
	if writable[intuticshim.IntuticGatesMountPath] || !writable[intuticshim.IntuticGatesEventsPath] {
		t.Errorf("mounts = %v, want the gates' volume read-only and only its events directory writable", writable)
	}
	gates := containers[len(containers)-1].(map[string]any)
	found := false
	for _, e := range gates["env"].([]any) {
		if e.(map[string]any)["name"] == "INTUTIC_GATES_HOOKS" && e.(map[string]any)["value"] == "claude-code" {
			found = true
		}
	}
	if !found {
		t.Errorf("the gates' env %v does not name the CLI to install the hook gate for", gates["env"])
	}
}
