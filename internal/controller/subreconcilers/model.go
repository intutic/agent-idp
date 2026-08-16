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

// ModelStub is the M2 placeholder for the model sub-reconciler. ManagedAgent.spec.model is
// a required field, so this facet is always "requested" — there is no NotRequested case.
// Real implementations land in M4 (ExternalAPI, via pkg/kagent + pkg/backends/external) and
// M8 (VLLM/SGLang, via pkg/ray + pkg/backends/vllmpool|vllmstandalone), selected through the
// pkg/backends registry rather than replacing this type directly.
type ModelStub struct{}

func (ModelStub) Name() string { return "model" }

func (ModelStub) ConditionType() string { return platformv1alpha1.ConditionModelReady }

func (ModelStub) Reconcile(_ context.Context, _ *platformv1alpha1.ManagedAgent) (Outcome, error) {
	return NotImplemented("ModelBackendNotImplemented"), nil
}

func (ModelStub) Teardown(_ context.Context, _ *platformv1alpha1.ManagedAgent) error {
	return nil
}
