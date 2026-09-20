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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1alpha1 "github.com/intutic/agent-idp/api/v1alpha1"
)

func testAgent() *platformv1alpha1.ManagedAgent {
	return &platformv1alpha1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "coding-helper", Namespace: "default"},
		Spec: platformv1alpha1.ManagedAgentSpec{
			Harness: platformv1alpha1.HarnessSpec{
				Type:          platformv1alpha1.HarnessTypeCustom,
				Image:         "ghcr.io/intutic/harness-echo:dev",
				SystemMessage: "You are a helpful assistant.",
			},
			Model: platformv1alpha1.ModelSpec{Model: "mockllm"},
			Sandbox: platformv1alpha1.SandboxSpec{
				Enabled: true,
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
	if got := u.GetLabels()[platformv1alpha1.LabelAgent]; got != ma.Name {
		t.Errorf("object label %s = %q, want %q", platformv1alpha1.LabelAgent, got, ma.Name)
	}
}

func TestBuildSandboxTemplate(t *testing.T) {
	ma := testAgent()
	const modelBaseURL = "http://mockllm:8000/v1"

	if _, err := BuildSandboxTemplate(ma, "", modelBaseURL, "default", "kagent", "agentidp-system", nil, nil, ""); err == nil {
		t.Fatal("expected an error for an empty image")
	}

	u, err := BuildSandboxTemplate(ma, ma.Spec.Harness.Image, modelBaseURL, "default", "kagent", "agentidp-system", nil, nil,
		"http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/default/coding-helper/")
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

	runtimeClass, found, _ := unstructured.NestedString(u.Object, "spec", "podTemplate", "spec", "runtimeClassName")
	if !found || runtimeClass != "gvisor" {
		t.Errorf("runtimeClassName = %q (found=%v), want gvisor", runtimeClass, found)
	}

	np, found, _ := unstructured.NestedMap(u.Object, "spec", "networkPolicy")
	if !found || len(np) == 0 {
		t.Error("expected a non-empty networkPolicy")
	}
}

func TestBuildSandboxTemplateOmitsRuntimeClassForRunc(t *testing.T) {
	ma := testAgent()
	ma.Spec.Sandbox.Runtime = "runc"

	u, err := BuildSandboxTemplate(ma, ma.Spec.Harness.Image, "", "default", "kagent", "agentidp-system", nil, nil, "")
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

	u, err := BuildSandboxTemplate(ma, ma.Spec.Harness.Image, "http://localhost:4000/v1",
		"default", "kagent", "agentidp-system", guardian, nil, "")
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
	if podLabels[platformv1alpha1.LabelInjectGuardian] != "true" {
		t.Errorf("podTemplate.metadata.labels[%q] = %q, want %q",
			platformv1alpha1.LabelInjectGuardian, podLabels[platformv1alpha1.LabelInjectGuardian], "true")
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

	u, err := BuildSandboxTemplate(ma, ma.Spec.Harness.Image, "http://localhost:4000/v1",
		"default", "kagent", "agentidp-system", guardian, nil, "")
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
	u, err := BuildSandboxTemplate(ma, ma.Spec.Harness.Image, "http://litellm.agentidp-system.svc.cluster.local:4000/v1",
		"default", "kagent", "agentidp-system", nil, nil, "")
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
