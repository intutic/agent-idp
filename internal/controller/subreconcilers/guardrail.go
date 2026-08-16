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

package subreconcilers

import (
	"context"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// GuardrailStub is the M2 placeholder for the guardrail sub-reconciler. Guardrails default
// to on (GuardrailSpec.DLP defaults to "intutic"), so this facet is requested unless a
// caller has explicitly opted out of both DLP and prompt-injection checks. M6 replaces this
// with the real guardian sidecar injection + GuardrailPolicy config rendering.
type GuardrailStub struct{}

func (GuardrailStub) Name() string { return "guardrail" }

func (GuardrailStub) ConditionType() string { return platformv1alpha1.ConditionGuardrailReady }

func (GuardrailStub) Reconcile(_ context.Context, ma *platformv1alpha1.ManagedAgent) (Outcome, error) {
	g := ma.Spec.Guardrails
	if (g.DLP == "" || g.DLP == "none") && (g.PromptInjection == "" || g.PromptInjection == "none") {
		return NotRequested("GuardrailsDisabled"), nil
	}
	return NotImplemented("GuardrailNotImplemented"), nil
}

func (GuardrailStub) Teardown(_ context.Context, _ *platformv1alpha1.ManagedAgent) error {
	return nil
}
