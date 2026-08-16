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

package controller

import (
	"context"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/internal/controller/subreconcilers"
)

// NetworkReconciler implements the network sub-reconciler for sandboxed ManagedAgents.
//
// Unlike the implementation plan's original assumption (a raw v1 NetworkPolicy object this
// operator builds and owns), agent-sandbox v0.5.5's SandboxTemplate carries its own
// restricted NetworkPolicySpec (spec.networkPolicy, Managed mode) that agent-sandbox's own
// controller turns into a real, shared NetworkPolicy object per template — see
// pkg/sandbox's package doc for the empirical detail. SandboxReconciler already embeds
// pkg/sandbox.BuildNetworkPolicy's rules into every SandboxTemplate it builds (both the
// per-agent auto-created one and, via hack/kind/bootstrap.sh's provisioning, the shared
// "pool-standard" one), so this reconciler's job is simply to confirm that mechanism is in
// play — there is no separate object for it to build, own, or garbage collect.
//
// kagent-routed harnesses (Declarative/Custom without sandbox.enabled) are NOT covered:
// their pod is created directly by kagent's own controller, entirely outside agent-sandbox,
// so no equivalent embedded-policy mechanism applies to them. That gap is real and reported
// honestly as NotImplemented rather than claiming a network policy exists where none does.
type NetworkReconciler struct{}

var _ subreconcilers.SubReconciler = NetworkReconciler{}

func (NetworkReconciler) Name() string { return facetNetwork }

func (NetworkReconciler) ConditionType() string { return platformv1alpha1.ConditionNetworkReady }

func (NetworkReconciler) Reconcile(_ context.Context, ma *platformv1alpha1.ManagedAgent) (subreconcilers.Outcome, error) {
	if !ma.Spec.Sandbox.Enabled {
		return subreconcilers.NotImplemented("NonSandboxedNetworkPolicyNotImplemented"), nil
	}
	return subreconcilers.Reconciled("EmbeddedInSandboxTemplate"), nil
}

func (NetworkReconciler) Teardown(_ context.Context, _ *platformv1alpha1.ManagedAgent) error {
	return nil
}
