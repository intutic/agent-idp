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

// Package harness holds the AGENTIDP_* env var contract every first-party harness image
// (images/harness-echo, and any future catalog wrapper) expects, shared by every adapter
// that launches a harness container — pkg/kagent's BYO Agent deployment and pkg/sandbox's
// SandboxTemplate podTemplate today; more as later milestones add invocation paths. Kept in
// one place so the contract can't drift between adapters.
package harness

import platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"

// BuildEnv renders the env contract as the []any-of-{name,value} shape every unstructured
// builder in this codebase uses for a container's env list (matching corev1.EnvVar's JSON
// shape without importing the typed corev1 package, per the SSA-discipline unstructured
// convention — see pkg/kagent's and pkg/sandbox's package docs).
func BuildEnv(ma *platformv1alpha1.ManagedAgent, modelBaseURL string) []any {
	var env []any
	add := func(name, value string) {
		if value == "" {
			return
		}
		env = append(env, map[string]any{"name": name, "value": value})
	}
	add("AGENTIDP_MODEL_BASE_URL", modelBaseURL)
	add("AGENTIDP_MODEL_NAME", ma.Spec.Model.Model)
	add("AGENTIDP_SYSTEM_MESSAGE", ma.Spec.Harness.SystemMessage)
	return env
}
