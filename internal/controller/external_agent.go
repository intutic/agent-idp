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
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/guardrails"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/harness"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/providerrouter"
)

// An External agent (harness.type External) runs off the platform: the harness, sandbox and
// network facets have nothing to do for it, the guardrail facet reports the gateway's
// enforcement, the model facet issues it a budgeted key for the model router when it has a
// model, and the gateway facet fronts its own URL — its only path in and its only guard, which
// is why GatewayReady counts toward its Ready (phase.go).

// reasonExternalHarness is the NotRequested reason of every facet with nothing to run for an
// External agent.
const reasonExternalHarness = "ExternalHarness"

func isExternal(ma *platformv1beta1.ManagedAgent) bool {
	return harness.RuntimeOf(ma) == harness.RuntimeExternal
}

// isModelClient reports an External agent with no A2A endpoint: an application that only calls
// the platform's models (harness.external.url unset). It has no route and no card.
func isModelClient(ma *platformv1beta1.ManagedAgent) bool {
	return isExternal(ma) && (ma.Spec.Harness.External == nil || ma.Spec.Harness.External.URL == "")
}

// reasonModelClient is the NotRequested reason of the gateway facet for a model client.
const reasonModelClient = "NoA2AEndpoint"

// reconcileExternal is the gateway facet for an External agent: an a2a backend carrying the
// agent's TLS and credential, the caller-authenticated route rewritten to the agent's own host
// and path, and the anonymous card route. The route forwards nothing while the agent's Tenant
// residency forbids it, or while the auth policy is not attached.
func (r *GatewayReconciler) reconcileExternal(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	if isModelClient(ma) {
		return subreconcilers.NotRequested(reasonModelClient), nil
	}
	ext := ma.Spec.Harness.External
	host, port, path, err := gateway.ParseExternalURL(ext.URL)
	if err != nil {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "InvalidExternalURL", Message: err.Error()}, nil
	}
	target := gateway.ExternalTarget{Host: host, Port: port, Path: path}
	if t := ext.TLS; t != nil {
		target.SNI = t.SNI
		if t.CASecretRef != nil {
			target.CASecret = t.CASecretRef.Name
		}
	}
	if a := ext.Auth; a != nil {
		if a.BearerTokenSecretRef != nil {
			target.BearerSecret, target.BearerKey = a.BearerTokenSecretRef.Name, a.BearerTokenSecretRef.Key
		}
		if a.ClientCertificateSecretRef != nil {
			target.ClientCertSecret = a.ClientCertificateSecretRef.Name
		}
	}
	// A missing Secret would leave the gateway dialing without the agent's credential or CA;
	// say which one, rather than let the backend fail somewhere the author does not look.
	if o, missing, err := r.externalSecretsPresent(ctx, ma.Namespace, target); err != nil || missing {
		return o, err
	}

	residency, err := providerrouter.ExternalAgentResidency(ctx, r.Client, ma)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("checking the External agent's residency: %w", err)
	}

	backend, err := gateway.BuildExternalBackend(ma.Namespace, ma.Name, target)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("building AgentgatewayBackend: %w", err)
	}
	if err := r.Applier.Apply(ctx, backend, ma); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("applying AgentgatewayBackend: %w", err)
	}
	guarded, authMsg, err := r.reconcileAuthPolicy(ctx, ma)
	if err != nil {
		return subreconcilers.Outcome{}, err
	}
	route, err := gateway.BuildA2ARoute(r.GatewayName, r.GatewayNamespace, ma.Namespace, ma.Name, path, port)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("building HTTPRoute: %w", err)
	}
	card, err := gateway.BuildA2ACardRoute(r.GatewayName, r.GatewayNamespace, ma.Namespace, ma.Name, path, port)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("building card HTTPRoute: %w", err)
	}
	for _, rt := range []*unstructured.Unstructured{route, card} {
		if err := gateway.RewriteHostname(rt, host); err != nil {
			return subreconcilers.Outcome{}, fmt.Errorf("rewriting %s's hostname: %w", rt.GetName(), err)
		}
	}
	if !guarded || !residency.Allowed {
		gateway.DropBackends(route)
	}
	for _, rt := range []*unstructured.Unstructured{route, card} {
		if err := r.Applier.Apply(ctx, rt, ma); err != nil {
			return subreconcilers.Outcome{}, fmt.Errorf("applying HTTPRoute %s: %w", rt.GetName(), err)
		}
	}
	ma.Status.Endpoint = gateway.Endpoint(r.GatewayName, r.GatewayNamespace, ma.Namespace, ma.Name)

	if !residency.Allowed {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reasonResidencyDenied, Message: residency.Reason}, nil
	}
	liveBackend := &unstructured.Unstructured{}
	liveBackend.SetGroupVersionKind(gateway.AgentgatewayBackendGVK)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(backend), liveBackend); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("reading back AgentgatewayBackend: %w", err)
	}
	if accepted, msg := gateway.BackendAccepted(liveBackend); !accepted {
		return subreconcilers.Outcome{Status: metav1.ConditionUnknown, Reason: "BackendNotAccepted", Message: msg, RequeueAfter: 15 * time.Second}, nil
	}
	for _, rt := range []*unstructured.Unstructured{route, card} {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(gateway.HTTPRouteGVK)
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(rt), live); err != nil {
			return subreconcilers.Outcome{}, fmt.Errorf("reading back HTTPRoute %s: %w", rt.GetName(), err)
		}
		if accepted, msg := gateway.RouteAccepted(live); !accepted {
			return subreconcilers.Outcome{Status: metav1.ConditionUnknown, Reason: "RouteNotAccepted",
				Message: rt.GetName() + ": " + msg, RequeueAfter: 15 * time.Second}, nil
		}
	}
	if !guarded {
		return subreconcilers.Outcome{Status: metav1.ConditionUnknown, Reason: "AuthPolicyNotAttached", Message: authMsg, RequeueAfter: 5 * time.Second}, nil
	}
	return subreconcilers.Reconciled("RouteAccepted"), nil
}

// reasonResidencyDenied is GatewayReady's reason while an External agent's residency does not
// satisfy its Tenant's: the route exists and forwards nothing.
const reasonResidencyDenied = "ResidencyDenied"

// externalSecretsPresent reports, as a False outcome, the first Secret target names that does
// not exist in namespace.
func (r *GatewayReconciler) externalSecretsPresent(ctx context.Context, namespace string, t gateway.ExternalTarget) (subreconcilers.Outcome, bool, error) {
	for _, s := range []struct{ name, key, what string }{
		{t.CASecret, "ca.crt", "tls.caSecretRef"},
		{t.ClientCertSecret, corev1.TLSPrivateKeyKey, "auth.clientCertificateSecretRef"},
		{t.BearerSecret, t.BearerKey, "auth.bearerTokenSecretRef"},
	} {
		if s.name == "" {
			continue
		}
		secret := &corev1.Secret{}
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: s.name}, secret)
		switch {
		case apierrors.IsNotFound(err):
			return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "ExternalSecretNotFound",
				Message: fmt.Sprintf("harness.external.%s: Secret %s/%s not found", s.what, namespace, s.name)}, true, nil
		case err != nil:
			return subreconcilers.Outcome{}, true, fmt.Errorf("reading Secret %s/%s: %w", namespace, s.name, err)
		case len(secret.Data[s.key]) == 0:
			return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "ExternalSecretNotFound",
				Message: fmt.Sprintf("harness.external.%s: Secret %s/%s has no %s", s.what, namespace, s.name, s.key)}, true, nil
		}
	}
	return subreconcilers.Outcome{}, false, nil
}

// reconcileExternal is the model facet for an External agent. Without spec.model there is
// nothing to wire (the agent brings its own model) and a key issued before is revoked. With
// one, the agent gets a virtual key for the model router, budgeted at
// guardrails.costCeilingUSD, which it presents on the gateway's /llm/ route
// (status.modelAccess); provider policy and residency gate it as for any agent.
func (r *KagentModelReconciler) reconcileExternal(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	if ma.Spec.Model.Backend == "" {
		if ma.Status.ModelAccess != nil && r.LiteLLM != nil {
			if err := r.LiteLLM.DeleteKey(ctx, litellm.KeyAlias(ma.Namespace, ma.Name)); err != nil {
				return subreconcilers.Outcome{}, fmt.Errorf("revoking the virtual key of a model that was removed: %w", err)
			}
		}
		ma.Status.ModelAccess = nil
		return subreconcilers.NotRequested("ExternalHarnessBringsItsModel"), nil
	}
	if r.LiteLLM == nil || r.GatewayName == "" {
		ma.Status.ModelAccess = nil
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "ModelRouterNotConfigured",
			Message: "an External agent reaches the platform's models through the model router on the gateway, and this operator runs without one of them"}, nil
	}
	decision, err := providerrouter.CheckAgent(ctx, r.Client, ma, "")
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("checking model provider policy: %w", err)
	}
	if !decision.Allowed {
		if err := r.LiteLLM.DeleteKey(ctx, litellm.KeyAlias(ma.Namespace, ma.Name)); err != nil {
			return subreconcilers.Outcome{}, fmt.Errorf("revoking LiteLLM virtual key after policy denial: %w", err)
		}
		ma.Status.ModelAccess = nil
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reasonProviderPolicyDenied, Message: decision.Reason}, nil
	}
	target, err := resolveModelTarget(ctx, r.Client, true, ma, "")
	if o, ok := modelTargetOutcome(err); ok {
		return o, nil
	} else if err != nil {
		return subreconcilers.Outcome{}, err
	}
	var budget *float64
	if c := ma.Spec.Guardrails.CostCeilingUSD; c != nil {
		b := c.AsApproximateFloat64()
		budget = &b
	}
	secret, err := ensureLiteLLMVirtualKeySecret(ctx, r.Client, r.Applier.Scheme, r.LiteLLM, ma, target.RouterModelName, budget)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("ensuring LiteLLM virtual key: %w", err)
	}
	baseURL, err := externalModelEndpoint(ctx, r.Client, ma, r.GatewayName, r.GatewayNamespace)
	if err != nil {
		return subreconcilers.Outcome{}, err
	}
	ma.Status.ModelAccess = &platformv1beta1.ModelAccessStatus{BaseURL: baseURL, APIKeySecret: secret, Model: target.RouterModelName}
	return subreconcilers.Reconciled("VirtualKeyIssued"), nil
}

// reconcileExternal is the guardrail facet for an External agent: no guardian runs (its model
// and tool calls happen off the platform), so the policy is the gateway's to apply, to the
// agent's requests and replies. Ready means the gateway can resolve and enforce it.
func (r *GuardrailReconciler) reconcileExternal(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	ref := ma.Spec.Guardrails.PolicyRef
	if ref == "" && !isModelClient(ma) {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "NoPolicyRef", Message: "guardrails requested but no policyRef resolved"}, nil
	}
	var gp *platformv1beta1.GuardrailPolicy
	if ref != "" {
		var err error
		if gp, err = resolveGuardianPolicy(ctx, r.Client, ma); err != nil {
			return subreconcilers.Outcome{}, err
		}
	}
	// A model client has no requests or replies at the gateway: only a policy that governs model
	// calls (intutic-proxy's) applies to it.
	if isModelClient(ma) && (gp == nil || gp.Spec.Provider != intuticshim.IntuticProxyProviderName) {
		if err := r.deleteExternalModelEndpoint(ctx, ma); err != nil {
			return subreconcilers.Outcome{}, err
		}
		return subreconcilers.Outcome{Status: metav1.ConditionTrue, Reason: reasonModelClient,
			Message: "a client of the platform's models only: no requests or replies at the gateway for a policy to apply to; dlp and promptInjection do not apply to its model calls unless its GuardrailPolicy's provider is intutic-proxy"}, nil
	}
	if gp == nil {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "PolicyNotFound", Message: "GuardrailPolicy " + ref + " not found"}, nil
	}
	if _, ok := guardrails.Get(gp.Spec.Provider); !ok {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "ProviderNotRegistered",
			Message: "guardrail provider " + gp.Spec.Provider + " is not registered in this operator build"}, nil
	}
	if gp.Spec.Provider == intuticshim.IntuticProxyProviderName {
		return r.reconcileExternalModelEndpoint(ctx, ma, gp)
	}
	if err := r.deleteExternalModelEndpoint(ctx, ma); err != nil {
		return subreconcilers.Outcome{}, err
	}
	return subreconcilers.Outcome{Status: metav1.ConditionTrue, Reason: "EnforcedAtGateway",
		Message: "the gateway applies GuardrailPolicy " + ref + " to the agent's requests and replies; its own model and tool calls run off the platform"}, nil
}

// reconcileExternalModelEndpoint is the guardrail facet for an External agent under an
// intutic-proxy policy, which governs model calls. An agent with a spec.model calls the
// platform's models, and its model endpoint (status.modelAccess) is its own: the gateway's
// ModelPath, served by a guardian Deployment with Intutic's proxy beside it, in front of the
// model router. The caller presents the agent's key, which the guardian passes on. An agent with
// no spec.model brings its own model, whose calls nothing on the platform sees.
func (r *GuardrailReconciler) reconcileExternalModelEndpoint(ctx context.Context, ma *platformv1beta1.ManagedAgent, gp *platformv1beta1.GuardrailPolicy) (subreconcilers.Outcome, error) {
	if ma.Spec.Model.Backend == "" {
		if err := r.deleteExternalModelEndpoint(ctx, ma); err != nil {
			return subreconcilers.Outcome{}, err
		}
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "ExternalAgentUnsupported",
			Message: "provider intutic-proxy governs model calls, and this External agent brings its own model: give it a spec.model, and it calls the platform's models through its own endpoint (status.modelAccess), behind its guardian and the Intutic proxy"}, nil
	}
	if r.Applier == nil || r.LiteLLM == nil || r.GatewayName == "" {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "ModelRouterNotConfigured",
			Message: "an External agent's model endpoint is its guardian on the gateway, in front of the model router, and this operator runs without one of them"}, nil
	}
	if reason, msg, err := intuticProxyProblem(ctx, r.Client, ma, gp); err != nil || reason != "" {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reason, Message: msg, RequeueAfter: time.Minute}, err
	}
	// Its model calls come through the gateway, whose pods its guardian admits.
	g := r.renderer()
	g.CallerNamespaces = append(g.CallerNamespaces, r.gatewayNamespace())
	ready, msg, err := g.ensureDeployment(ctx, ma, gp, true, false)
	if err != nil {
		return subreconcilers.Outcome{}, err
	}
	route, err := gateway.BuildModelRoute(r.GatewayName, r.GatewayNamespace, ma.Namespace, ma.Name, guardianServiceName(ma), intuticshim.SidecarPort)
	if err != nil {
		return subreconcilers.Outcome{}, err
	}
	if err := r.Applier.Apply(ctx, route, ma); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("applying the model endpoint's route: %w", err)
	}
	if !ready {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "GuardianNotReady", Message: msg, RequeueAfter: 10 * time.Second}, nil
	}
	return subreconcilers.Outcome{Status: metav1.ConditionTrue, Reason: "GovernedAtModelEndpoint",
		Message: "the agent's model calls go through its endpoint (status.modelAccess), its guardian and the Intutic proxy; the gateway applies GuardrailPolicy " + gp.Name + " to its requests and replies"}, nil
}

// deleteExternalModelEndpoint removes an External agent's model endpoint: its route and guardian.
func (r *GuardrailReconciler) deleteExternalModelEndpoint(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	if r.Applier == nil {
		return nil
	}
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(gateway.HTTPRouteGVK)
	route.SetName(gateway.ModelRouteName(ma.Name))
	route.SetNamespace(ma.Namespace)
	if err := r.Client.Delete(ctx, route); client.IgnoreNotFound(err) != nil && !meta.IsNoMatchError(err) {
		return fmt.Errorf("deleting the model endpoint's route: %w", err)
	}
	return r.renderer().deleteDeployment(ctx, ma)
}

// externalModelEndpoint is where an External agent with a spec.model calls the platform's
// models: its own endpoint when its GuardrailPolicy is intutic-proxy's, else the gateway's model
// router route.
func externalModelEndpoint(ctx context.Context, c client.Client, ma *platformv1beta1.ManagedAgent, gatewayName, gatewayNamespace string) (string, error) {
	gp, err := resolveGuardianPolicy(ctx, c, ma)
	if err != nil {
		return "", err
	}
	if gp != nil && gp.Spec.Provider == intuticshim.IntuticProxyProviderName {
		return gateway.ModelEndpoint(gatewayName, gatewayNamespace, ma.Namespace, ma.Name), nil
	}
	return gateway.LLMEndpoint(gatewayName, gatewayNamespace), nil
}
