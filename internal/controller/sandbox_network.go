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
//   - kagent 0.10.x (v1alpha2): kagent runs a pod per agent, labelled platform.agentidp.io/agent
//     by pkg/kagent's builders; this reconciler owns pkg/netpolicy.BuildAgentNetworkPolicy over
//     it. NetworkPolicyApplied.
type NetworkReconciler struct {
	Client  client.Client
	Applier *Applier
	Kagent  KagentOptions
	// SystemNamespace is the release namespace (gateway, LiteLLM, tools); empty means the
	// platform default. SystemIngressPodSelectors are the gateway callers in it — see
	// SandboxReconciler.SystemIngressPodSelectors.
	SystemNamespace           string
	SystemIngressPodSelectors []map[string]string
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
		if r.Client != nil {
			// A sandboxed agent has no kagent pod of its own; drop a policy left from before.
			if err := r.Teardown(ctx, ma); err != nil {
				return subreconcilers.Outcome{}, err
			}
		}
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
	if r.Applier == nil {
		return subreconcilers.Outcome{}, fmt.Errorf("NetworkReconciler: Applier is required for a kagent 0.10.x agent's NetworkPolicy")
	}
	np := r.agentPolicy(ma)
	if err := r.Applier.Apply(ctx, np, ma); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("applying %s: %w", np.Name, err)
	}
	return subreconcilers.Reconciled("NetworkPolicyApplied"), nil
}

func (r *NetworkReconciler) agentPolicy(ma *platformv1beta1.ManagedAgent) *networkingv1.NetworkPolicy {
	systemNamespace := r.SystemNamespace
	if systemNamespace == "" {
		systemNamespace = defaultSystemNamespace
	}
	return netpolicy.BuildAgentNetworkPolicy(ma.Namespace, ma.Name, r.Kagent.namespace(), systemNamespace, r.SystemIngressPodSelectors)
}

// Teardown removes the kagent 0.10.x agent policy; the owner reference covers agent deletion,
// this covers an agent that became sandboxed while it lives on.
func (r *NetworkReconciler) Teardown(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	if r.Client == nil {
		return nil
	}
	if err := r.Client.Delete(ctx, r.agentPolicy(ma)); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting agent NetworkPolicy: %w", err)
	}
	return nil
}
