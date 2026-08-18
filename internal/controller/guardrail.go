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
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/internal/controller/subreconcilers"
	"github.com/ishangupta-ds/agent-idp/pkg/guardrails"
)

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=guardrailpolicies,verbs=get;list;watch

// GuardrailReconciler implements the guardrail sub-reconciler for ManagedAgent.spec.guardrails.
// Real enforcement (the M6 guardian sidecar) is only wired for sandboxed harnesses today —
// SandboxReconciler injects it directly (see that reconciler's reconcileGuardian). This
// reconciler's job is narrower: report whether the resolved GuardrailPolicy is valid, and
// report honestly (NotImplemented, not a false True) for the two paths that resolve a valid
// policy but still can't actually enforce it:
//   - the kagent-routed path (sandbox disabled), which has no sidecar-injection mechanism
//     yet (that requires a pod-mutating webhook retrofitted onto a pod this operator doesn't
//     build itself — a documented follow-up, not silently assumed to work).
//   - the shared-warm-pool sandboxed path (spec.sandbox.warmPool set, the default once
//     sandbox is enabled): SandboxReconciler only injects guardian into the per-agent
//     SandboxTemplate it builds itself for the auto-pool (cold-start) path — a shared
//     SandboxWarmPool's podTemplate is fixed and pre-provisioned, so there is no per-agent
//     injection point (see SandboxReconciler.reconcileAutoPool's doc). Reporting True here
//     for that case would claim guardian is protecting traffic that is, in fact, unguarded.
type GuardrailReconciler struct {
	Client client.Client
}

// guardrailDisabledValue is GuardrailSpec.DLP/PromptInjection's "off" enum value.
const guardrailDisabledValue = "none"

var _ subreconcilers.SubReconciler = (*GuardrailReconciler)(nil)

func (r *GuardrailReconciler) Name() string { return facetGuardrail }

func (r *GuardrailReconciler) ConditionType() string {
	return platformv1alpha1.ConditionGuardrailReady
}

func (r *GuardrailReconciler) Reconcile(ctx context.Context, ma *platformv1alpha1.ManagedAgent) (subreconcilers.Outcome, error) {
	g := ma.Spec.Guardrails
	if (g.DLP == "" || g.DLP == guardrailDisabledValue) && (g.PromptInjection == "" || g.PromptInjection == guardrailDisabledValue) {
		return subreconcilers.NotRequested("GuardrailsDisabled"), nil
	}

	if !ma.Spec.Sandbox.Enabled {
		return subreconcilers.NotImplemented("KagentRoutedGuardrailNotImplemented"), nil
	}
	if ma.Spec.Sandbox.WarmPool != "" {
		return subreconcilers.NotImplemented("SharedWarmPoolGuardrailNotImplemented"), nil
	}

	policyName := g.PolicyRef
	if policyName == "" {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "NoPolicyRef", Message: "guardrails requested but no policyRef resolved"}, nil
	}

	gp := &platformv1alpha1.GuardrailPolicy{}
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: policyName}, gp)
	switch {
	case apierrors.IsNotFound(err):
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "PolicyNotFound", Message: "GuardrailPolicy " + policyName + " not found"}, nil
	case err != nil:
		return subreconcilers.Outcome{}, err
	}

	if _, ok := guardrails.Get(gp.Spec.Provider); !ok {
		return subreconcilers.Outcome{
			Status: metav1.ConditionFalse, Reason: "ProviderNotRegistered",
			Message: "guardrail provider " + gp.Spec.Provider + " is not registered in this operator build",
		}, nil
	}

	if unsupported := unsupportedFields(gp); len(unsupported) > 0 {
		return subreconcilers.Outcome{
			Status: metav1.ConditionFalse, Reason: "UnsupportedField",
			Message: "GuardrailPolicy " + policyName + " requests fields this build cannot enforce: " + strings.Join(unsupported, "; "),
		}, nil
	}

	return subreconcilers.Reconciled("PolicyResolved"), nil
}

// unsupportedFields reports which requested GuardrailPolicy fields this operator build
// genuinely cannot enforce — as opposed to fields MapPolicy simply forgot to translate
// (that silent-drop gap is what M14 closed; see intuticshim.MapPolicy's doc). Each entry
// here is a real, documented capability boundary:
//   - dlp.pii requires the presidio provider (PII detection is out of scope for the
//     intutic shim's own secret-pattern scanner — see GuardrailDLPSpec.PII's doc).
//   - promptInjection requires the nemo provider (intutic implements no such scanning).
//   - egress.allow has no live enforcement path at all yet, regardless of provider:
//     guardian only ever runs in "-mode=sidecar" today (see cmd/guardian/main.go);
//     nothing in this operator launches "-mode=egress-gateway", so an egress allowlist is
//     now correctly *mapped* into Config (MapPolicy no longer drops it) but nothing reads
//     that mapped config to actually gate tool-call egress.
func unsupportedFields(gp *platformv1alpha1.GuardrailPolicy) []string {
	var unsupported []string
	if gp.Spec.DLP.PII && gp.Spec.Provider != "presidio" {
		unsupported = append(unsupported, "dlp.pii (requires provider=presidio)")
	}
	if gp.Spec.PromptInjection.Enabled && gp.Spec.Provider != "nemo" {
		unsupported = append(unsupported, "promptInjection.enabled (requires provider=nemo)")
	}
	if len(gp.Spec.Egress.Allow) > 0 || gp.Spec.Egress.DefaultPolicy == "allow" {
		unsupported = append(unsupported, "egress (no live enforcement path yet — guardian never runs in -mode="+egressGatewayMode+")")
	}
	return unsupported
}

// egressGatewayMode names cmd/guardian's unwired egress-gateway mode — referenced only in
// the diagnostic message above; not exported anywhere as a shared constant since it's a
// cmd/guardian flag value, not a package API.
const egressGatewayMode = "egress-gateway"

func (r *GuardrailReconciler) Teardown(_ context.Context, _ *platformv1alpha1.ManagedAgent) error {
	// Nothing owned directly: the ConfigMap/sidecar this facet's policy backs are owned
	// and torn down by SandboxReconciler (the only reconciler that actually creates them
	// today — see this type's doc).
	return nil
}
