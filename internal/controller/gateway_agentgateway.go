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
	"net/url"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/internal/controller/subreconcilers"
	"github.com/ishangupta-ds/agent-idp/pkg/gateway"
	"github.com/ishangupta-ds/agent-idp/pkg/harness"
	"github.com/ishangupta-ds/agent-idp/pkg/kagent"
)

// +kubebuilder:rbac:groups=agentgateway.dev,resources=agentgatewaybackends,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;update;patch

// GatewayReconciler implements the M15 gateway sub-reconciler: per D14, agentgateway is
// the one A2A traffic plane every ManagedAgent invocation crosses, regardless of harness
// type. It runs AFTER facetHarness/facetSandbox in reconcileOrder — both already set
// ma.Status.Endpoint to their own direct address (kagent's A2A gateway URL, or a sandboxed
// agent's headless Service URL); this reconciler resolves the SAME per-agent backend those
// point at, provisions an AgentgatewayBackend + HTTPRoute fronting it (see pkg/gateway's
// doc for why that's the agent's own per-agent Service, not kagent-controller's shared
// gateway), and overwrites ma.Status.Endpoint with the unified gateway URL — the ordering
// alone is what makes "gateway URL always" true, no change needed to either of those
// reconcilers' own logic.
type GatewayReconciler struct {
	Client client.Client
	// Applier issues the SSA patches for the per-agent AgentgatewayBackend/HTTPRoute.
	Applier *Applier
	// GatewayName/GatewayNamespace name the one shared Gateway (chart-created, see
	// templates/agentgateway/gateway.yaml) every per-agent HTTPRoute attaches to. Empty
	// GatewayName means this facet is disabled — see Reconcile's NotRequested path.
	GatewayName      string
	GatewayNamespace string
}

var _ subreconcilers.SubReconciler = (*GatewayReconciler)(nil)

func (r *GatewayReconciler) Name() string { return facetGateway }

func (r *GatewayReconciler) ConditionType() string { return platformv1alpha1.ConditionGatewayReady }

func (r *GatewayReconciler) Reconcile(ctx context.Context, ma *platformv1alpha1.ManagedAgent) (subreconcilers.Outcome, error) {
	if r.GatewayName == "" {
		return subreconcilers.NotRequested("GatewayDisabled"), nil
	}
	if ma.Status.Endpoint == "" {
		// facetHarness/facetSandbox haven't resolved their own direct endpoint yet (e.g.
		// the sandbox isn't claimed, or the kagent Agent hasn't been created) — nothing
		// for this facet to front. Not a failure: it converges once they do.
		return subreconcilers.Outcome{Status: metav1.ConditionUnknown, Reason: "WaitingForHarnessEndpoint"}, nil
	}

	host, port, err := r.backendTarget(ma)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("resolving gateway backend target: %w", err)
	}

	backend, err := gateway.BuildA2ABackend(ma.Namespace, ma.Name, host, port)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("building AgentgatewayBackend: %w", err)
	}
	if err := r.Applier.Apply(ctx, backend, ma); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("applying AgentgatewayBackend: %w", err)
	}

	route, err := gateway.BuildA2ARoute(r.GatewayName, r.GatewayNamespace, ma.Namespace, ma.Name, port)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("building HTTPRoute: %w", err)
	}
	if err := r.Applier.Apply(ctx, route, ma); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("applying HTTPRoute: %w", err)
	}

	// Set regardless of acceptance below, matching KagentHarnessReconciler's own doc: it
	// becomes valid exactly once Accepted goes true, and callers should not have to
	// re-derive it.
	ma.Status.Endpoint = gateway.Endpoint(r.GatewayName, r.GatewayNamespace, ma.Namespace, ma.Name)

	liveRoute := &unstructured.Unstructured{}
	liveRoute.SetGroupVersionKind(gateway.HTTPRouteGVK)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(route), liveRoute); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("reading back HTTPRoute: %w", err)
	}
	accepted, msg := gateway.RouteAccepted(liveRoute)
	if !accepted {
		return subreconcilers.Outcome{
			Status: metav1.ConditionUnknown, Reason: "RouteNotAccepted", Message: msg, RequeueAfter: 15 * time.Second,
		}, nil
	}

	return subreconcilers.Reconciled("RouteAccepted"), nil
}

// backendTarget resolves the per-agent Service host:port this agent's AgentgatewayBackend
// should point at. Sandboxed agents already carry it encoded in ma.Status.Endpoint (set by
// SandboxReconciler.resolveEndpoint, e.g. "http://<fqdn>:8080/v1/tasks") — parsed back out
// rather than re-queried, since that reconciler already ran this pass and is the single
// source of truth for it. Non-sandboxed (kagent-routed) agents get their own per-agent
// Service, named after the agent (see kagent.AgentName's doc and pkg/gateway's package doc
// for why this is the target, not kagent-controller's shared multi-tenant A2A gateway).
func (r *GatewayReconciler) backendTarget(ma *platformv1alpha1.ManagedAgent) (string, int32, error) {
	if ma.Spec.Sandbox.Enabled {
		u, err := url.Parse(ma.Status.Endpoint)
		if err != nil {
			return "", 0, fmt.Errorf("parsing sandbox endpoint %q: %w", ma.Status.Endpoint, err)
		}
		if u.Hostname() == "" {
			return "", 0, fmt.Errorf("sandbox endpoint %q has no host", ma.Status.Endpoint)
		}
		return u.Hostname(), harness.Port, nil
	}
	return fmt.Sprintf("%s.%s.svc.cluster.local", kagent.AgentName(ma), ma.Namespace), harness.Port, nil
}

func (r *GatewayReconciler) Teardown(_ context.Context, _ *platformv1alpha1.ManagedAgent) error {
	// No-op: the AgentgatewayBackend/HTTPRoute this facet creates carry an ownerRef to ma
	// (see Applier.Apply's doc) — Kubernetes garbage-collects them on ManagedAgent
	// deletion, the same pattern GuardrailReconciler's Teardown doc describes.
	return nil
}
