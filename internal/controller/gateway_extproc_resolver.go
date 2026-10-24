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
	"encoding/json"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/agentcard"
	"github.com/intutic/agent-idp/pkg/guardrails"
)

// GatewayExtProcResolver implements gatewayextproc.PolicyResolver against live cluster
// state. cmd/gateway-extproc is a SEPARATE binary/pod/ServiceAccount from the operator
// (see charts/agent-idp/templates/agentgateway/extproc.yaml for its own dedicated,
// least-privilege ClusterRole — deliberately NOT the operator's shared manager-role, which
// carries far more than the get/list/watch on ManagedAgent/GuardrailPolicy this type
// needs) — this type just reuses the exact same ManagedAgent -> GuardrailPolicy ->
// registered Provider resolution chain GuardrailReconciler already implements for
// condition-reporting purposes, since both need the identical lookup. Every early
// return with ok=false mirrors GuardrailReconciler.Reconcile's own "guardrails disabled/
// not requested" checks — see that type's doc — except errors here are reported to the
// caller (gatewayextproc.Server) to log-and-fail-open, never to fail closed, per
// pkg/gatewayextproc's package doc.
type GatewayExtProcResolver struct {
	Client client.Client
}

// Tenant is the agent's spec.tenantRef, for decision records (gatewayextproc.TenantResolver);
// empty when the agent has none or cannot be read.
func (r *GatewayExtProcResolver) Tenant(ctx context.Context, namespace, name string) string {
	ma := &platformv1beta1.ManagedAgent{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, ma); err != nil {
		return ""
	}
	return ma.Spec.TenantRef
}

// External reports whether the agent runs off the platform (gatewayextproc.ExternalResolver). An
// agent that cannot be read is treated as the platform's, the fail-open posture of this hook:
// the worst that follows is a session id reaching an upstream.
func (r *GatewayExtProcResolver) External(ctx context.Context, namespace, name string) bool {
	ma := &platformv1beta1.ManagedAgent{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, ma); err != nil {
		return false
	}
	return isExternal(ma)
}

// GuardianHolds reports whether the agent runs a guardian sidecar that enforces its policy on
// every model call (gatewayextproc.GuardianResolver): the gateway then defers a hold to it, and the
// harness shows the held call on its task (contract 0.3, §3a). A kagent-run agent's guardian
// Deployment holds its calls too, but kagent's runtime shows nothing of it on the task, so the
// gateway keeps that hold. An agent that cannot be read gets no deferral, the gateway's own
// fail-closed hold.
func (r *GatewayExtProcResolver) GuardianHolds(ctx context.Context, namespace, name string) bool {
	ma := &platformv1beta1.ManagedAgent{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, ma); err != nil {
		return false
	}
	gp, err := resolveGuardianPolicy(ctx, r.Client, ma)
	if err != nil {
		return false
	}
	return guardianModeFor(ma, true, gp) == guardianSidecar
}

func (r *GatewayExtProcResolver) Resolve(ctx context.Context, namespace, name string) (guardrails.Provider, guardrails.GuardrailConfig, bool, error) {
	ma := &platformv1beta1.ManagedAgent{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, ma); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, guardrails.GuardrailConfig{}, false, nil
		}
		return nil, guardrails.GuardrailConfig{}, false, err
	}

	g := ma.Spec.Guardrails
	if (g.DLP == "" || g.DLP == guardrailDisabledValue) && (g.PromptInjection == "" || g.PromptInjection == guardrailDisabledValue) {
		return nil, guardrails.GuardrailConfig{}, false, nil
	}
	if g.PolicyRef == "" {
		return nil, guardrails.GuardrailConfig{}, false, nil
	}

	gp := &platformv1beta1.GuardrailPolicy{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: g.PolicyRef}, gp); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, guardrails.GuardrailConfig{}, false, nil
		}
		return nil, guardrails.GuardrailConfig{}, false, err
	}

	factory, ok := guardrails.Get(gp.Spec.Provider)
	if !ok {
		return nil, guardrails.GuardrailConfig{}, false, nil
	}
	provider := factory()

	cfg, err := provider.MapPolicy(*gp)
	if err != nil {
		return nil, guardrails.GuardrailConfig{}, false, err
	}
	return provider, cfg, true, nil
}

// GatewayExtProcCardSource implements gatewayextproc.CardSource (M22): it renders a
// ManagedAgent's AgentCard as the A2A discovery document. Only a card whose projection has
// succeeded (Projected=True) is served — an unprojected card has no endpoint or skills yet,
// and serving it would advertise less than the agent's own card does.
type GatewayExtProcCardSource struct {
	Client client.Client
}

func (c *GatewayExtProcCardSource) Card(ctx context.Context, namespace, name string) ([]byte, bool, error) {
	card := &platformv1beta1.AgentCard{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, card); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	// No endpoint yet means the agent's gateway route hasn't converged when the card was
	// last projected; serving a discovery document with no url would be worse than letting
	// the agent answer until the next refresh.
	if !conditionTrue(card.Status.Conditions, conditionAgentCardProjected) || card.Status.Endpoint == "" {
		return nil, false, nil
	}
	doc, err := json.Marshal(agentcard.ToA2A(card))
	if err != nil {
		return nil, false, err
	}
	return doc, true, nil
}
