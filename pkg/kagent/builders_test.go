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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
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
	u, err := BuildModelConfig(V1alpha3, ma, "", "coding-helper-litellm-key")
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
	u, err := BuildModelConfig(V1alpha3, ma, "", "")
	if err != nil {
		t.Fatalf("BuildModelConfig: %v", err)
	}
	if got := u.GetName(); got != "coding-helper-model" {
		t.Errorf("name = %q, want coding-helper-model", got)
	}
	if got := u.GetNamespace(); got != "team-alpha" {
		t.Errorf("namespace = %q, want team-alpha", got)
	}
	if gvk := u.GroupVersionKind(); gvk != V1alpha3.ModelConfigGVK() {
		t.Errorf("GVK = %v, want %v", gvk, V1alpha3.ModelConfigGVK())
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
	u, err := BuildModelConfig(V1alpha3, ma, "http://mockllm.agentidp-system.svc.cluster.local:8000/v1", "")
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

	if _, err := BuildModelConfig(V1alpha3, ma, "", ""); err == nil {
		t.Fatal("expected an error for an unmapped provider with no baseURL override")
	}

	u, err := BuildModelConfig(V1alpha3, ma, "http://litellm.agentidp-system.svc.cluster.local:4000/v1", "")
	if err != nil {
		t.Fatalf("BuildModelConfig with override: %v", err)
	}
	provider, _, _ := unstructured.NestedString(u.Object, "spec", "provider")
	if provider != ProviderOpenAI {
		t.Errorf("unmapped provider with a baseURL override should render provider=OpenAI, got %q", provider)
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
