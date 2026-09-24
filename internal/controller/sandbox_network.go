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
	"fmt"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/netpolicy"
)

// NetworkReconciler implements the network sub-reconciler for sandboxed ManagedAgents.
//
// Unlike the implementation plan's original assumption (a raw v1 NetworkPolicy object this
// operator builds and owns), agent-sandbox v0.5.5's SandboxTemplate carries its own
// restricted NetworkPolicySpec (spec.networkPolicy, Managed mode) that agent-sandbox's own
// controller turns into a real, shared NetworkPolicy object per template — see
// pkg/sandbox's package doc for the empirical detail. SandboxReconciler embeds
// pkg/sandbox.BuildNetworkPolicy's rules into every per-agent SandboxTemplate it builds, and
// the chart spells the same rules out on the shared "pool-standard" template
// (charts/agent-idp/templates/sandboxpool/pool-standard.yaml), so this reconciler's job is
// simply to confirm that mechanism is in play — there is no separate object for it to build,
// own, or garbage collect.
//
// kagent-routed harnesses (Declarative/Custom without sandbox.enabled) are NOT covered:
// their pod is created directly by kagent's own controller, entirely outside agent-sandbox,
// so no equivalent embedded-policy mechanism applies to them. That gap is real and reported
// honestly as NotImplemented rather than claiming a network policy exists where none does.
type NetworkReconciler struct {
	Client client.Client
	Kagent KagentOptions
}

var _ subreconcilers.SubReconciler = (*NetworkReconciler)(nil)

func (*NetworkReconciler) Name() string { return facetNetwork }

func (*NetworkReconciler) ConditionType() string { return platformv1beta1.ConditionNetworkReady }

func (r *NetworkReconciler) Reconcile(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	if ma.Spec.Sandbox.Enabled {
		return subreconcilers.Reconciled("EmbeddedInSandboxTemplate"), nil
	}
	if r.Kagent.API.IsV1alpha3() && r.Client != nil {
		// A Substrate actor runs in the namespace's shared WorkerPool; the Workspace reconciler
		// owns one NetworkPolicy over that pool's workers (pkg/netpolicy). Isolation is per pool
		// and namespace — every actor on the pool shares it — which is what this condition says.
		np := &networkingv1.NetworkPolicy{}
		key := client.ObjectKey{Namespace: ma.Namespace, Name: netpolicy.WorkerPoolPolicyName(r.Kagent.workerPool())}
		if err := r.Client.Get(ctx, key, np); err != nil {
			if apierrors.IsNotFound(err) {
				return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "WorkerPoolNetworkPolicyMissing",
					Message: "no NetworkPolicy over this namespace's Substrate WorkerPool: create a Workspace (spec.tenantRef) for the namespace so the operator provisions it"}, nil
			}
			return subreconcilers.Outcome{}, fmt.Errorf("reading %s: %w", key, err)
		}
		return subreconcilers.Outcome{Status: metav1.ConditionTrue, Reason: "WorkerPoolNetworkPolicy",
			Message: "shared with every agent on WorkerPool " + r.Kagent.workerPool() + " in this namespace"}, nil
	}
	return subreconcilers.NotImplemented("NonSandboxedNetworkPolicyNotImplemented"), nil
}

func (*NetworkReconciler) Teardown(_ context.Context, _ *platformv1beta1.ManagedAgent) error {
	return nil
}
