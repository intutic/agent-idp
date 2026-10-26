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
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/harness"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/sessionrouter"
)

// +kubebuilder:rbac:groups=agentgateway.dev,resources=agentgatewaybackends,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=agentgateway.dev,resources=agentgatewaypolicies,verbs=get;list;watch;create;update;patch;delete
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

	// SessionRouterHost/SessionRouterPort address the gateway's session router (M5b), the
	// upstream every sandbox.scope=session agent's backend points at instead of a pod: the
	// router reads x-agentidp-session and forwards to that session's own sandbox. Empty host
	// disables session-scoped routing (the facet reports SessionRouterNotConfigured).
	SessionRouterHost string
	SessionRouterPort int32

	// Kagent says which kagent API non-sandboxed agents run on. Under v1alpha3 there is no
	// per-agent Service to front, so those agents route through the session router too.
	Kagent KagentOptions

	// InboundAuth are the issuers whose JWTs callers must present on every agent's A2A route
	// (P7; pkg/gateway's auth.go). Empty leaves the routes open, which the chart allows in
	// devMode only.
	InboundAuth []gateway.JWTProvider
}

// errSessionRouterNotConfigured is backendTarget's answer for a session-scoped agent when no
// router address was wired in.
var errSessionRouterNotConfigured = errors.New("sandbox.scope=session agents need the session router (SESSION_ROUTER_ADDR), which is not configured")

var _ subreconcilers.SubReconciler = (*GatewayReconciler)(nil)

func (r *GatewayReconciler) Name() string { return facetGateway }

func (r *GatewayReconciler) ConditionType() string { return platformv1beta1.ConditionGatewayReady }

func (r *GatewayReconciler) Reconcile(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	if r.GatewayName == "" {
		if isExternal(ma) {
			// The gateway is an External agent's only path, and its only guard (admission
			// refuses one without it; this is an operator started without the gateway since).
			return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "GatewayDisabled",
				Message: "an External agent is reached only through the gateway, which this operator runs without"}, nil
		}
		return subreconcilers.NotRequested("GatewayDisabled"), nil
	}
	if isExternal(ma) {
		return r.reconcileExternal(ctx, ma)
	}
	if ma.Status.Endpoint == "" && !r.viaSessionRouter(ma) {
		// facetHarness/facetSandbox haven't resolved their own direct endpoint yet (e.g.
		// the sandbox isn't claimed, or the kagent Agent hasn't been created) — nothing
		// for this facet to front. Not a failure: it converges once they do. A session-scoped
		// agent never has an agent-level endpoint; its backend is the session router.
		return subreconcilers.Outcome{Status: metav1.ConditionUnknown, Reason: "WaitingForHarnessEndpoint"}, nil
	}

	// An agent-scoped upstream goes through the session router's agent path too: the router
	// translates the A2A version it does not speak (a class that declares a2aVersions), and
	// answers the push-config calls, which the platform delivers, not the sandbox. Only with no
	// router configured does an upstream that speaks both versions get the gateway straight.
	versions, err := a2aUpstreamVersions(ctx, r.Client, ma)
	if err != nil {
		return subreconcilers.Outcome{}, err
	}
	translated := !r.viaSessionRouter(ma) && (r.SessionRouterHost != "" || !speaksBoth(versions))
	rewriteTo := "/"
	if translated {
		rewriteTo = sessionrouter.AgentPath(ma.Namespace, ma.Name)
	}

	host, port, err := r.backendTarget(ma, translated)
	if errors.Is(err, errSessionRouterNotConfigured) {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "SessionRouterNotConfigured", Message: err.Error()}, nil
	}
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

	// The auth policy goes first, and until the gateway reports it attached the route carries no
	// backend: an agent is never reachable without the caller's token, not even for the moment
	// between the route's acceptance and the policy's.
	guarded, authMsg, err := r.reconcileAuthPolicy(ctx, ma)
	if err != nil {
		return subreconcilers.Outcome{}, err
	}
	route, err := gateway.BuildA2ARoute(r.GatewayName, r.GatewayNamespace, ma.Namespace, ma.Name, rewriteTo, port)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("building HTTPRoute: %w", err)
	}
	if !guarded {
		gateway.DropBackends(route)
	}
	if err := r.Applier.Apply(ctx, route, ma); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("applying HTTPRoute: %w", err)
	}
	card, err := gateway.BuildA2ACardRoute(r.GatewayName, r.GatewayNamespace, ma.Namespace, ma.Name, rewriteTo, port)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("building card HTTPRoute: %w", err)
	}
	if err := r.Applier.Apply(ctx, card, ma); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("applying card HTTPRoute: %w", err)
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
	if !guarded {
		return subreconcilers.Outcome{
			Status: metav1.ConditionUnknown, Reason: "AuthPolicyNotAttached", Message: authMsg, RequeueAfter: 5 * time.Second,
		}, nil
	}
	liveCard := &unstructured.Unstructured{}
	liveCard.SetGroupVersionKind(gateway.HTTPRouteGVK)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(card), liveCard); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("reading back card HTTPRoute: %w", err)
	}
	if accepted, msg := gateway.RouteAccepted(liveCard); !accepted {
		return subreconcilers.Outcome{
			Status: metav1.ConditionUnknown, Reason: "CardRouteNotAccepted", Message: msg, RequeueAfter: 15 * time.Second,
		}, nil
	}

	return subreconcilers.Reconciled("RouteAccepted"), nil
}

// reconcileAuthPolicy applies the policy requiring a caller's JWT on ma's A2A route and reports
// whether the gateway has attached it (with its message while it has not). Without inbound
// auth the route is open by configuration: a policy left from before is removed, and the route
// counts as guarded.
func (r *GatewayReconciler) reconcileAuthPolicy(ctx context.Context, ma *platformv1beta1.ManagedAgent) (bool, string, error) {
	if len(r.InboundAuth) == 0 {
		stale := &unstructured.Unstructured{}
		stale.SetGroupVersionKind(gateway.AgentgatewayPolicyGVK)
		stale.SetNamespace(ma.Namespace)
		stale.SetName(gateway.AuthPolicyName(ma.Name))
		if err := r.Client.Delete(ctx, stale); client.IgnoreNotFound(err) != nil {
			return false, "", fmt.Errorf("removing the A2A auth policy: %w", err)
		}
		return true, "", nil
	}
	policy, err := gateway.BuildA2AAuthPolicy(ma.Namespace, ma.Name, r.InboundAuth)
	if err != nil {
		return false, "", fmt.Errorf("building the A2A auth policy: %w", err)
	}
	if err := r.Applier.Apply(ctx, policy, ma); err != nil {
		return false, "", fmt.Errorf("applying the A2A auth policy: %w", err)
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(gateway.AgentgatewayPolicyGVK)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(policy), live); err != nil {
		return false, "", fmt.Errorf("reading back the A2A auth policy: %w", err)
	}
	attached, msg := gateway.PolicyAttached(live)
	return attached, msg, nil
}

// backendTarget resolves the per-agent Service host:port this agent's AgentgatewayBackend
// should point at. Sandboxed agents already carry it encoded in ma.Status.Endpoint (set by
// SandboxReconciler.resolveEndpoint, e.g. "http://<fqdn>:8080/v1/tasks") — parsed back out
// rather than re-queried, since that reconciler already ran this pass and is the single
// source of truth for it. Non-sandboxed (kagent-routed) agents get their own per-agent
// Service, named after the agent (see kagent.AgentName's doc and pkg/gateway's package doc
// for why this is the target, not kagent-controller's shared multi-tenant A2A gateway).
// viaSessionRouter reports whether ma's requests need the second hop the session router
// provides: a per-session sandbox pod (sandbox.scope=session), or — on kagent 1.0 — an
// Session reached over gRPC, which the router bridges to (item 3, S7/S8). kagent v1 runs
// agents as Substrate actors, so there is no per-agent Service for this facet to front.
func (r *GatewayReconciler) viaSessionRouter(ma *platformv1beta1.ManagedAgent) bool {
	return ma.Spec.Sandbox.SessionScoped() || servedByKagentInstance(ma)
}

// servedByKagentInstance reports whether ma's sessions are kagent 1.0 Sessions: every agent
// kagent runs itself. The gateway routes those through the session router's gRPC bridge, and the
// session broker creates one instance per session.
func servedByKagentInstance(ma *platformv1beta1.ManagedAgent) bool {
	return harness.RuntimeOf(ma) == harness.RuntimeKagent
}

func (r *GatewayReconciler) backendTarget(ma *platformv1beta1.ManagedAgent, translated bool) (string, int32, error) {
	if r.viaSessionRouter(ma) || translated {
		if r.SessionRouterHost == "" {
			return "", 0, errSessionRouterNotConfigured
		}
		return r.SessionRouterHost, r.SessionRouterPort, nil
	}
	if harness.RuntimeOf(ma) == harness.RuntimeSandbox {
		u, err := url.Parse(ma.Status.Endpoint)
		if err != nil {
			return "", 0, fmt.Errorf("parsing sandbox endpoint %q: %w", ma.Status.Endpoint, err)
		}
		if u.Hostname() == "" {
			return "", 0, fmt.Errorf("sandbox endpoint %q has no host", ma.Status.Endpoint)
		}
		// The sandbox endpoint names the port its sandbox serves the contract on (a class's
		// a2aPort); one without a port is on the contract's.
		if p, err := strconv.Atoi(u.Port()); err == nil && p > 0 && p <= 65535 {
			return u.Hostname(), int32(p), nil
		}
		return u.Hostname(), harness.Port, nil
	}
	return fmt.Sprintf("%s.%s.svc.cluster.local", kagent.AgentName(ma), ma.Namespace), harness.Port, nil
}

func (r *GatewayReconciler) Teardown(_ context.Context, _ *platformv1beta1.ManagedAgent) error {
	// No-op: the AgentgatewayBackend/HTTPRoute this facet creates carry an ownerRef to ma
	// (see Applier.Apply's doc) — Kubernetes garbage-collects them on ManagedAgent
	// deletion, the same pattern GuardrailReconciler's Teardown doc describes.
	return nil
}
