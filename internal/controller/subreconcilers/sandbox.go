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

// SandboxStub is the M2 placeholder for the sandbox sub-reconciler. Unlike model/harness,
// sandbox.enabled is optional (default false), so this stub already implements the
// NotRequested branch correctly — only the "enabled but not yet built" branch changes when
// M5 lands the real agent-sandbox v1beta1 adapter (SandboxTemplate/WarmPool/Claim).
type SandboxStub struct{}

func (SandboxStub) Name() string { return "sandbox" }

func (SandboxStub) ConditionType() string { return platformv1alpha1.ConditionSandboxReady }

func (SandboxStub) Reconcile(_ context.Context, ma *platformv1alpha1.ManagedAgent) (Outcome, error) {
	if !ma.Spec.Sandbox.Enabled {
		return NotRequested("SandboxDisabled"), nil
	}
	return NotImplemented("SandboxNotImplemented"), nil
}

func (SandboxStub) Teardown(_ context.Context, _ *platformv1alpha1.ManagedAgent) error {
	return nil
}
