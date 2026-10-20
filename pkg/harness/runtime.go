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

package harness

import platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"

// Runtime is where a ManagedAgent's harness runs. Every facet that branches on it asks
// RuntimeOf, so the harness, sandbox, gateway and session paths cannot disagree about an agent
// (they did: the session broker once treated a sandboxed Custom agent as kagent-routed).
type Runtime string

const (
	// RuntimeSandbox is agent-sandbox: a SandboxClaim on the per-agent or a shared pool.
	RuntimeSandbox Runtime = "Sandbox"
	// RuntimeKagent is kagent itself: a Declarative agent, or a harness of the platform's own run
	// by kagent (a BYO Agent on kagent 0.10.x, a byo Harness through arc-kagent-bridge on 1.0).
	RuntimeKagent Runtime = "Kagent"
	// RuntimeExternal is off the platform: an External agent the gateway fronts and nothing runs.
	RuntimeExternal Runtime = "External"
)

// RuntimeOf reports where ma's harness runs.
func RuntimeOf(ma *platformv1beta1.ManagedAgent) Runtime {
	if ma.Spec.Harness.Type == platformv1beta1.HarnessTypeExternal {
		return RuntimeExternal
	}
	if ma.Spec.Sandbox.IsEnabled() {
		return RuntimeSandbox
	}
	return RuntimeKagent
}
