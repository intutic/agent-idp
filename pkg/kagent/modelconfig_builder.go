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
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// ModelConfigName is the deterministic name of the kagent ModelConfig generated for ma.
func ModelConfigName(ma *platformv1beta1.ManagedAgent) string {
	return ma.Name + "-model"
}

// APIKeySecretKey is the fixed key this adapter expects within a ManagedAgent's
// spec.model.apiKeySecret Secret — our own convention (LLD's example convention), not a
// kagent requirement.
const APIKeySecretKey = "api-key"

// BuildModelConfig renders a kagent ModelConfig (at api's version — the spec fields this
// adapter sets are identical in v1alpha2 and v1alpha3) for ma's
// ExternalAPI backend, as a minimal unstructured object — only the fields this adapter
// manages (see the package doc's SSA-discipline note).
//
// baseURL, when non-empty, overrides the provider's default endpoint (used to route
// through the guardian sidecar once M6 lands, or directly at a test double like mockllm in
// e2e). When empty, only providers kagent supports natively (anthropic, openai) are valid;
// every other provider identifier requires an explicit baseURL until M7's router lands
// full multi-provider routing (LiteLLM's native provider prefixes, Chinese-provider
// endpoints, budgets) — hardcoding unverified vendor endpoints here would be premature.
//
// GOTCHA (verified empirically, kind, Aug 2026): kagent's model routing pattern-matches on
// the MODEL NAME string, not only on the explicit provider field — a model name like
// "claude-sonnet" is routed through Anthropic-shaped API calls even when
// spec.provider=OpenAI and spec.openAI.baseUrl is set, which 404s against an
// OpenAI-compatible test double (the two vendors' chat-completion paths differ). When
// baseURL is set for e2e/dev purposes, callers must pick a model name that does not collide
// with a recognized vendor pattern (this is exactly why images/mockllm and the M4 e2e suite
// use a neutral name like "mockllm", never "claude-*"/"gpt-*"). M7's router design should
// account for this: LiteLLM's provider-prefixed model naming convention (e.g.
// "openai/<name>") sidesteps the ambiguity that a bare vendor-flavored name creates.
func BuildModelConfig(
	api API, ma *platformv1beta1.ManagedAgent, baseURL, apiKeySecretOverride string,
) (*unstructured.Unstructured, error) {
	return BuildModelConfigWithOptions(api, ma, ModelConfigOptions{BaseURL: baseURL, APIKeySecret: apiKeySecretOverride})
}

// ModelConfigOptions are the operator-decided parts of a ModelConfig.
type ModelConfigOptions struct {
	// BaseURL overrides the provider's endpoint (LiteLLM, or the agent's guardian).
	BaseURL string
	// APIKeySecret, when set, replaces ma.Spec.Model.APIKeySecret (the M7 provider router's
	// per-agent virtual-key Secret, or the guardian placeholder).
	APIKeySecret string
	// Model, when set, replaces ma.Spec.Model.Model as the requested model: a self-hosted
	// agent requests its ModelPool's router name (ModelPool.status.liteLLMModelName), or the
	// pool's baseModel when the operator runs without a router.
	Model string
	// APIKeyPassthrough renders spec.apiKeyPassthrough and no apiKeySecret at all: kagent's
	// ADK then forwards the inbound A2A bearer as the model API key. The kagent 1.0 path uses
	// it so a per-session key minted by the operator reaches LiteLLM (Part 1 S4); it makes the
	// gateway's session router the only way to call the agent, since nothing else sends a key.
	APIKeyPassthrough bool
}

// BuildModelConfigWithOptions is BuildModelConfig with every option spelled out.
func BuildModelConfigWithOptions(api API, ma *platformv1beta1.ManagedAgent, opts ModelConfigOptions) (*unstructured.Unstructured, error) {
	baseURL := opts.BaseURL
	provider, err := resolveProvider(ma.Spec.Model.Provider, baseURL)
	if err != nil {
		return nil, err
	}

	model := ma.Spec.Model.Model
	if opts.Model != "" {
		model = opts.Model
	}
	spec := map[string]any{
		"model":    model,
		"provider": provider,
	}
	apiKeySecret := ma.Spec.Model.APIKeySecret
	if opts.APIKeySecret != "" {
		apiKeySecret = opts.APIKeySecret
	}
	switch {
	case opts.APIKeyPassthrough:
		// The caller's A2A bearer is the model key. kagent 1.0 renamed the field in alpha5
		// (tokenPassthrough); both are mutually exclusive with apiKeySecret.
		field := "apiKeyPassthrough"
		if api.IsV1alpha3() {
			field = "tokenPassthrough"
		}
		spec[field] = true
	case apiKeySecret != "":
		spec["apiKeySecret"] = apiKeySecret
		spec["apiKeySecretKey"] = APIKeySecretKey
	}
	if baseURL != "" {
		openAI := map[string]any{"baseUrl": baseURL}
		switch provider {
		case ProviderAnthropic:
			spec["anthropic"] = openAI // kagent's per-provider sub-objects all expose baseUrl the same way
		default:
			spec["openAI"] = openAI
		}
	}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(api.ModelConfigGVK())
	u.SetName(ModelConfigName(ma))
	u.SetNamespace(ma.Namespace)
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building ModelConfig spec: %w", err)
	}
	return u, nil
}

func resolveProvider(ourProvider, baseURL string) (string, error) {
	if native, ok := kagentProvider(ourProvider); ok {
		return native, nil
	}
	if baseURL == "" {
		return "", fmt.Errorf("provider %q has no kagent-native mapping and no baseURL override was given "+
			"(only anthropic/openai are natively supported before the M7 provider router lands)", ourProvider)
	}
	return ProviderOpenAI, nil
}

// ModelConfigReady reads the Accepted condition off a live kagent ModelConfig object.
func ModelConfigReady(u *unstructured.Unstructured) (bool, string) {
	return conditionStatus(u, conditionAccepted)
}

// conditionStatus is a small helper shared by ModelConfigReady/AgentReady: reads
// status.conditions[] off an unstructured kagent object (both Agent and ModelConfig use
// the standard []metav1.Condition shape) and returns whether condType is True, plus its
// message for diagnostics.
func conditionStatus(u *unstructured.Unstructured, condType string) (bool, string) {
	conditions, found, err := unstructured.NestedSlice(u.Object, "status", "conditions")
	if err != nil || !found {
		return false, "no status.conditions found"
	}
	for _, c := range conditions {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if cm[jsonKeyType] != condType {
			continue
		}
		status, _ := cm[jsonKeyStatus].(string)
		message, _ := cm["message"].(string)
		return status == string(metav1.ConditionTrue), message
	}
	return false, fmt.Sprintf("condition %q not present", condType)
}
