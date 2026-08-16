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

// HarnessStub is the M2 placeholder for the harness sub-reconciler. Like model,
// ManagedAgent.spec.harness is required, so this facet is always requested. M4 replaces
// this with the real kagent Agent (Declarative/BYO) mapping described in the
// implementation plan's harness strategy: catalog harness types run inside an
// agent-sandbox Sandbox by default (see the sandbox sub-reconciler, M5), not through
// kagent's own AgentHarness — that CRD's backend enum has no bring-your-own mechanism.
type HarnessStub struct{}

func (HarnessStub) Name() string { return "harness" }

func (HarnessStub) ConditionType() string { return platformv1alpha1.ConditionHarnessReady }

func (HarnessStub) Reconcile(_ context.Context, _ *platformv1alpha1.ManagedAgent) (Outcome, error) {
	return NotImplemented("HarnessNotImplemented"), nil
}

func (HarnessStub) Teardown(_ context.Context, _ *platformv1alpha1.ManagedAgent) error {
	return nil
}
