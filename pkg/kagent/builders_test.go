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
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/harness"
)

func testAgent(name string) *platformv1beta1.ManagedAgent {
	return &platformv1beta1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-alpha"},
		Spec: platformv1beta1.ManagedAgentSpec{
			Harness: platformv1beta1.HarnessSpec{
				Type:          platformv1beta1.HarnessTypeDeclarative,
				SystemMessage: "You are helpful.",
			},
			Model: platformv1beta1.ModelSpec{
				Backend:      platformv1beta1.ModelBackendExternalAPI,
				Provider:     "anthropic",
				Model:        "claude-sonnet",
				APIKeySecret: "anthropic-key",
			},
		},
	}
}

func TestBuildModelConfig_APIKeySecretOverride(t *testing.T) {
	ma := testAgent("coding-helper")
	u, err := BuildModelConfig(V1alpha2, ma, "", "coding-helper-litellm-key")
	if err != nil {
		t.Fatalf("BuildModelConfig: %v", err)
	}
	secret, _, _ := unstructured.NestedString(u.Object, "spec", "apiKeySecret")
	if secret != "coding-helper-litellm-key" {
		t.Errorf("apiKeySecret = %q, want the override, not ma.Spec.Model.APIKeySecret (%q)",
			secret, ma.Spec.Model.APIKeySecret)
	}
}

func TestBuildModelConfig_NativeProviderNoOverride(t *testing.T) {
	ma := testAgent("coding-helper")
	u, err := BuildModelConfig(V1alpha2, ma, "", "")
	if err != nil {
		t.Fatalf("BuildModelConfig: %v", err)
	}
	if got := u.GetName(); got != "coding-helper-model" {
		t.Errorf("name = %q, want coding-helper-model", got)
	}
	if got := u.GetNamespace(); got != "team-alpha" {
		t.Errorf("namespace = %q, want team-alpha", got)
	}
	if gvk := u.GroupVersionKind(); gvk != ModelConfigGVK {
		t.Errorf("GVK = %v, want %v", gvk, ModelConfigGVK)
	}

	provider, _, _ := unstructured.NestedString(u.Object, "spec", "provider")
	if provider != ProviderAnthropic {
		t.Errorf("provider = %q, want %q", provider, ProviderAnthropic)
	}
	if _, found, _ := unstructured.NestedMap(u.Object, "spec", "anthropic"); found {
		t.Error("no baseURL override was given; spec.anthropic should be absent, not a zero-value map")
	}
	secret, _, _ := unstructured.NestedString(u.Object, "spec", "apiKeySecret")
	if secret != "anthropic-key" {
		t.Errorf("apiKeySecret = %q, want anthropic-key", secret)
	}
	secretKey, _, _ := unstructured.NestedString(u.Object, "spec", "apiKeySecretKey")
	if secretKey != APIKeySecretKey {
		t.Errorf("apiKeySecretKey = %q, want %q", secretKey, APIKeySecretKey)
	}
}

func TestBuildModelConfig_WithBaseURLOverride(t *testing.T) {
	ma := testAgent("coding-helper")
	u, err := BuildModelConfig(V1alpha2, ma, "http://mockllm.agentidp-system.svc.cluster.local:8000/v1", "")
	if err != nil {
		t.Fatalf("BuildModelConfig: %v", err)
	}
	baseURL, found, _ := unstructured.NestedString(u.Object, "spec", "anthropic", "baseUrl")
	if !found || baseURL != "http://mockllm.agentidp-system.svc.cluster.local:8000/v1" {
		t.Errorf("spec.anthropic.baseUrl = %q (found=%v), want the override URL", baseURL, found)
	}
}

func TestBuildModelConfig_UnknownProviderRequiresBaseURL(t *testing.T) {
	ma := testAgent("coding-helper")
	ma.Spec.Model.Provider = "deepseek"

	if _, err := BuildModelConfig(V1alpha2, ma, "", ""); err == nil {
		t.Fatal("expected an error for an unmapped provider with no baseURL override")
	}

	u, err := BuildModelConfig(V1alpha2, ma, "http://litellm.agentidp-system.svc.cluster.local:4000/v1", "")
	if err != nil {
		t.Fatalf("BuildModelConfig with override: %v", err)
	}
	provider, _, _ := unstructured.NestedString(u.Object, "spec", "provider")
	if provider != ProviderOpenAI {
		t.Errorf("unmapped provider with a baseURL override should render provider=OpenAI, got %q", provider)
	}
}

func TestBuildDeclarativeAgent(t *testing.T) {
	ma := testAgent("coding-helper")
	one := int32(2)
	ma.Spec.Replicas = &one

	u, err := BuildDeclarativeAgent(ma, nil)
	if err != nil {
		t.Fatalf("BuildDeclarativeAgent: %v", err)
	}
	if got := u.GetName(); got != "coding-helper" {
		t.Errorf("name = %q, want coding-helper", got)
	}
	typ, _, _ := unstructured.NestedString(u.Object, "spec", jsonKeyType)
	if typ != agentTypeDeclarative {
		t.Errorf("spec.type = %q, want %q", typ, agentTypeDeclarative)
	}
	modelConfig, _, _ := unstructured.NestedString(u.Object, "spec", "declarative", "modelConfig")
	if modelConfig != "coding-helper-model" {
		t.Errorf("spec.declarative.modelConfig = %q, want coding-helper-model", modelConfig)
	}
	sysMsg, _, _ := unstructured.NestedString(u.Object, "spec", "declarative", "systemMessage")
	if sysMsg != "You are helpful." {
		t.Errorf("systemMessage = %q", sysMsg)
	}
	execCode, _, _ := unstructured.NestedBool(u.Object, "spec", "declarative", "executeCodeBlocks")
	if execCode {
		t.Error("executeCodeBlocks must default to false: code execution belongs in agent-sandbox, not kagent's runtime pod")
	}
	replicas, _, _ := unstructured.NestedInt64(u.Object, "spec", "declarative", "deployment", "replicas")
	if replicas != 2 {
		t.Errorf("deployment.replicas = %d, want 2", replicas)
	}
	if _, found, _ := unstructured.NestedMap(u.Object, "spec", "byo"); found {
		t.Error("spec.byo must be absent for a Declarative agent")
	}
}

func TestBuildBYOAgent(t *testing.T) {
	ma := testAgent("custom-harness")
	ma.Spec.Harness = platformv1beta1.HarnessSpec{
		Type:  platformv1beta1.HarnessTypeCustom,
		Image: "ghcr.io/agentidp/harness-echo:v0.1.0",
	}

	u, err := BuildBYOAgent(ma, harness.Resolve(ma.Spec.Harness, nil), "http://mockllm.agentidp-system.svc.cluster.local:8000/v1", ma.Spec.Model.Model, nil,
		"http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/default/custom-harness/", "")
	if err != nil {
		t.Fatalf("BuildBYOAgent: %v", err)
	}
	typ, _, _ := unstructured.NestedString(u.Object, "spec", jsonKeyType)
	if typ != agentTypeBYO {
		t.Errorf("spec.type = %q, want %q", typ, agentTypeBYO)
	}
	image, _, _ := unstructured.NestedString(u.Object, "spec", "byo", "deployment", "image")
	if image != "ghcr.io/agentidp/harness-echo:v0.1.0" {
		t.Errorf("image = %q", image)
	}

	env, _, _ := unstructured.NestedSlice(u.Object, "spec", "byo", "deployment", "env")
	got := map[string]string{}
	for _, e := range env {
		em := e.(map[string]any)
		got[em["name"].(string)] = em["value"].(string)
	}
	if got["AGENTIDP_MODEL_BASE_URL"] != "http://mockllm.agentidp-system.svc.cluster.local:8000/v1" {
		t.Errorf("AGENTIDP_MODEL_BASE_URL = %q", got["AGENTIDP_MODEL_BASE_URL"])
	}
	if got["AGENTIDP_MODEL_NAME"] != "claude-sonnet" {
		t.Errorf("AGENTIDP_MODEL_NAME = %q", got["AGENTIDP_MODEL_NAME"])
	}
	if got["AGENTIDP_A2A_URL"] != "http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/default/custom-harness/" {
		t.Errorf("AGENTIDP_A2A_URL = %q", got["AGENTIDP_A2A_URL"])
	}

	if _, found, _ := unstructured.NestedMap(u.Object, "spec", "declarative"); found {
		t.Error("spec.declarative must be absent for a BYO agent")
	}
}

func TestBuildBYOAgent_RequiresImage(t *testing.T) {
	ma := testAgent("custom-harness")
	if _, err := BuildBYOAgent(ma, harness.Container{}, "", "", nil, "", ""); err == nil {
		t.Fatal("expected an error when image is empty")
	}
}

func TestAgentEndpoint(t *testing.T) {
	ma := testAgent("coding-helper")
	got := AgentEndpoint(ma, "")
	want := "http://kagent-controller.kagent.svc.cluster.local:8083/api/a2a/team-alpha/coding-helper"
	if got != want {
		t.Errorf("AgentEndpoint = %q, want %q", got, want)
	}

	got = AgentEndpoint(ma, "custom-kagent-ns")
	want = "http://kagent-controller.custom-kagent-ns.svc.cluster.local:8083/api/a2a/team-alpha/coding-helper"
	if got != want {
		t.Errorf("AgentEndpoint with explicit namespace = %q, want %q", got, want)
	}
}

func TestAgentReady(t *testing.T) {
	cases := []struct {
		name       string
		conditions []any
		wantReady  bool
	}{
		{
			name: "Ready true wins",
			conditions: []any{
				map[string]any{jsonKeyType: conditionAccepted, jsonKeyStatus: string(metav1.ConditionTrue)},
				map[string]any{jsonKeyType: conditionReady, jsonKeyStatus: string(metav1.ConditionTrue)},
			},
			wantReady: true,
		},
		{
			name: "Ready false, even if Accepted true",
			conditions: []any{
				map[string]any{jsonKeyType: conditionAccepted, jsonKeyStatus: string(metav1.ConditionTrue)},
				map[string]any{
					jsonKeyType: conditionReady, jsonKeyStatus: string(metav1.ConditionFalse),
					"message": "Deployment is not ready",
				},
			},
			wantReady: false,
		},
		{
			name: "no Ready condition yet, falls back to Accepted",
			conditions: []any{
				map[string]any{jsonKeyType: conditionAccepted, jsonKeyStatus: string(metav1.ConditionTrue)},
			},
			wantReady: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := &unstructured.Unstructured{Object: map[string]any{}}
			if err := unstructured.SetNestedSlice(u.Object, tc.conditions, "status", "conditions"); err != nil {
				t.Fatal(err)
			}
			ready, _ := AgentReady(u)
			if ready != tc.wantReady {
				t.Errorf("AgentReady() = %v, want %v", ready, tc.wantReady)
			}
		})
	}
}

func TestBuildModelConfigWithOptions_Passthrough(t *testing.T) {
	ma := testAgent("passthrough")
	ma.Spec.Model.APIKeySecret = "provider-key"
	u, err := BuildModelConfigWithOptions(V1alpha3, ma, ModelConfigOptions{BaseURL: "http://litellm:4000/v1", APIKeyPassthrough: true})
	if err != nil {
		t.Fatal(err)
	}
	spec, _, _ := unstructured.NestedMap(u.Object, "spec")
	if spec["tokenPassthrough"] != true {
		t.Errorf("kagent 1.0's tokenPassthrough must be set: %v", spec)
	}
	if _, has := spec["apiKeyPassthrough"]; has {
		t.Errorf("apiKeyPassthrough was renamed tokenPassthrough in kagent 1.0.0-alpha5: %v", spec)
	}
	if _, has := spec["apiKeySecret"]; has {
		t.Errorf("tokenPassthrough and apiKeySecret are mutually exclusive in kagent's CRD: %v", spec)
	}
	if u.GroupVersionKind().Group != GroupV1 {
		t.Errorf("group = %s, want %s", u.GroupVersionKind().Group, GroupV1)
	}
}

func TestBuildBYOAgent_CommandArgsEnv(t *testing.T) {
	ma := testAgent("custom-cmd")
	ma.Spec.Harness = platformv1beta1.HarnessSpec{
		Type: platformv1beta1.HarnessTypeCustom, Image: "img:1",
		Command: []string{"python", "-m", "harness"}, Args: []string{"--verbose"},
		Env: []platformv1beta1.HarnessEnvVar{{Name: "LOG_LEVEL", Value: "debug"}},
	}
	u, err := BuildBYOAgent(ma, harness.Resolve(ma.Spec.Harness, nil), "http://mockllm:8000/v1", "m", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	// kagent's BYO deployment takes the entrypoint as one string and the rest as args.
	if cmd, _, _ := unstructured.NestedString(u.Object, "spec", "byo", "deployment", "cmd"); cmd != "python" {
		t.Errorf("cmd = %q, want the command's first element", cmd)
	}
	args, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "byo", "deployment", "args")
	if !slices.Equal(args, []string{"-m", "harness", "--verbose"}) {
		t.Errorf("args = %v, want the rest of the command, then args", args)
	}
	env, _, _ := unstructured.NestedSlice(u.Object, "spec", "byo", "deployment", "env")
	found := false
	for _, e := range env {
		if m := e.(map[string]any); m["name"] == "LOG_LEVEL" && m["value"] == "debug" {
			found = true
		}
	}
	if !found {
		t.Errorf("LOG_LEVEL missing from %v", env)
	}

	plain := testAgent("custom-plain")
	plain.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: "img:1"}
	u, _ = BuildBYOAgent(plain, harness.Resolve(plain.Spec.Harness, nil), "http://mockllm:8000/v1", "m", nil, "", "")
	for _, k := range []string{"cmd", "args"} {
		if _, found, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", "byo", "deployment", k); found {
			t.Errorf("%s set without spec.harness.command/args", k)
		}
	}
}
