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

// NetworkReconciler implements the network sub-reconciler: every ManagedAgent's pods sit
// behind a NetworkPolicy with the same pinholes (DNS, kagent, the release namespace, the
// namespace's guardian proxies; ingress from the gateway callers and the own namespace), and
// NetworkReady says where that policy lives:
//   - sandboxed: agent-sandbox v0.5.5's SandboxTemplate carries its own restricted
//     NetworkPolicySpec (spec.networkPolicy, Managed mode) that agent-sandbox's controller turns
//     into a real NetworkPolicy per template — SandboxReconciler embeds pkg/sandbox.BuildNetworkPolicy's
//     rules into every per-agent template, and the chart spells the same rules out on the
//     shared "pool-standard" template. EmbeddedInSandboxTemplate.
//   - kagent 1.0 (v1alpha3): actors run in the namespace's shared Substrate WorkerPool; the
//     Workspace reconciler owns one policy over the pool's workers (pkg/netpolicy). Isolation
//     is per pool and namespace, and the condition says so: WorkerPoolNetworkPolicy /
//     WorkerPoolNetworkPolicyMissing.
type NetworkReconciler struct {
	Client client.Client
	Kagent KagentOptions
}

var _ subreconcilers.SubReconciler = (*NetworkReconciler)(nil)

func (*NetworkReconciler) Name() string { return facetNetwork }

func (*NetworkReconciler) ConditionType() string { return platformv1beta1.ConditionNetworkReady }

func (r *NetworkReconciler) Reconcile(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	if isExternal(ma) {
		// No pod of the agent's runs here; the gateway's own egress policy (the chart's
		// agentgateway.externalEgress) is what lets the gateway reach it.
		return subreconcilers.NotRequested(reasonExternalHarness), nil
	}
	if ma.Spec.Sandbox.IsEnabled() {
		return subreconcilers.Reconciled("EmbeddedInSandboxTemplate"), nil
	}
	// A Substrate actor runs in the namespace's shared WorkerPool; the Workspace reconciler owns
	// one NetworkPolicy over that pool's workers (pkg/netpolicy). Isolation is per pool and
	// namespace — every actor on the pool shares it — which is what this condition says.
	class, classOutcome, err := agentSandboxClass(ctx, r.Client, ma)
	if err != nil || classOutcome != nil {
		return ptrOutcome(classOutcome), err
	}
	pool := r.Kagent.workerPoolFor(class)
	np := &networkingv1.NetworkPolicy{}
	key := client.ObjectKey{Namespace: ma.Namespace, Name: netpolicy.WorkerPoolPolicyName(pool)}
	if err := r.Client.Get(ctx, key, np); err != nil {
		if apierrors.IsNotFound(err) {
			return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "WorkerPoolNetworkPolicyMissing",
				Message: "no NetworkPolicy over this namespace's Substrate WorkerPool: create a Workspace (spec.tenantRef) for the namespace so the operator provisions it"}, nil
		}
		return subreconcilers.Outcome{}, fmt.Errorf("reading %s: %w", key, err)
	}
	return subreconcilers.Outcome{Status: metav1.ConditionTrue, Reason: "WorkerPoolNetworkPolicy",
		Message: "shared with every agent on WorkerPool " + pool + " in this namespace"}, nil
}

// Teardown has nothing to remove: the policies an agent runs under are its sandbox template's or
// its namespace's WorkerPool policy, which their own owners manage.
func (r *NetworkReconciler) Teardown(context.Context, *platformv1beta1.ManagedAgent) error {
	return nil
}
