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

// kagent's ModelConfig.spec.provider enum (v1alpha2, verified against the live CRD).
const (
	ProviderAnthropic = "Anthropic"
	ProviderOpenAI    = "OpenAI"
)

// nativeProviders maps our provider identifiers (api/v1alpha1.AllowedProviders) to a
// kagent-native provider enum value, for the handful kagent supports directly. Every other
// provider — aggregators, self-hosted, and every Chinese-origin provider — is OpenAI-
// compatible and gets rendered as ModelConfig.spec.provider=OpenAI with an explicit
// openAI.baseUrl override (see BuildModelConfig), matching the design doc's "integration =
// base-URL + key + model-name swap" framing for those providers.
var nativeProviders = map[string]string{
	"anthropic": ProviderAnthropic,
	"openai":    ProviderOpenAI,
}

// kagentProvider returns the kagent-native provider enum value for our provider
// identifier, and whether one exists. When false, the caller renders provider=OpenAI with
// an explicit base URL instead (see BuildModelConfig).
func kagentProvider(ourProvider string) (string, bool) {
	p, ok := nativeProviders[ourProvider]
	return p, ok
}
