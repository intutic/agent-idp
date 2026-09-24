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
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/guardrails"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/sandbox"
)

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=guardrailpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services;configmaps;secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete

// GuardrailReconciler implements the guardrail sub-reconciler for ManagedAgent.spec.guardrails:
// it resolves the GuardrailPolicy, checks this build can enforce it, and makes sure a guardian
// is in the agent's model path (see guardian.go for the three shapes). What it reports:
//   - GuardrailsDisabled (not requested): DLP and prompt injection both off.
//   - GuardianUnavailable (False): guardrails requested but the operator has no LiteLLM, so
//     there is no credential for a guardian to hold and nothing runs one. Never reported True
//     here — that was the pre-A1 false "PolicyResolved".
//   - NoPolicyRef / PolicyNotFound / ProviderNotRegistered / UnsupportedField (False).
//   - SidecarInjected (True) / SidecarMissing (False): the per-agent sandbox pool's template
//     carries the guardian container (SandboxReconciler injects it; this facet verifies).
//   - SharedPoolUnguarded (False): a shared warm pool's template is fixed, so nothing guards
//     the agent — admission denies this combination now (Slice A2); legacy objects report it.
//   - GuardianDeploymentReady (True) / GuardianDeploymentNotReady (False): the kagent-routed
//     shape, a per-agent guardian Deployment this facet owns.
type GuardrailReconciler struct {
	Client  client.Client
	Applier *Applier
	// LiteLLM/LiteLLMBaseURL/GuardianImage/SystemNamespace mirror SandboxReconciler's fields:
	// the guardian's upstream, its credential source, its image and the approvals API's home.
	LiteLLM         *litellm.Client
	LiteLLMBaseURL  string
	GuardianImage   string
	SystemNamespace string
	// SubstrateNamespace and KagentNamespace are where a kagent-routed agent's model calls
	// come from (Substrate's egress gateway; kagent's own pods) — the guardian's NetworkPolicy
	// admits them. Empty means the platform defaults.
	SubstrateNamespace string
	KagentNamespace    string
}

// guardrailDisabledValue is GuardrailSpec.DLP/PromptInjection's "off" enum value.
const guardrailDisabledValue = "none"

var _ subreconcilers.SubReconciler = (*GuardrailReconciler)(nil)

func (r *GuardrailReconciler) Name() string { return facetGuardrail }

func (r *GuardrailReconciler) ConditionType() string {
	return platformv1beta1.ConditionGuardrailReady
}

func (r *GuardrailReconciler) renderer() guardianRenderer {
	return guardianRenderer{Client: r.Client, Applier: r.Applier, LiteLLM: r.LiteLLM,
		LiteLLMBaseURL: r.LiteLLMBaseURL, GuardianImage: r.GuardianImage, SystemNamespace: r.SystemNamespace,
		CallerNamespaces: []string{
			SubstrateOptions{Namespace: r.SubstrateNamespace}.namespace(),
			KagentOptions{Namespace: r.KagentNamespace}.namespace(),
		}}
}

func (r *GuardrailReconciler) Reconcile(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	g := ma.Spec.Guardrails
	if (g.DLP == "" || g.DLP == guardrailDisabledValue) && (g.PromptInjection == "" || g.PromptInjection == guardrailDisabledValue) {
		return subreconcilers.NotRequested("GuardrailsDisabled"), nil
	}
	if r.LiteLLM == nil {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "GuardianUnavailable",
			Message: "guardrails requested but this operator has no LiteLLM configured: no credential for a guardian to hold, so no guardian runs"}, nil
	}
	if g.PolicyRef == "" {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "NoPolicyRef", Message: "guardrails requested but no policyRef resolved"}, nil
	}
	gp, err := resolveGuardianPolicy(ctx, r.Client, ma)
	if err != nil {
		return subreconcilers.Outcome{}, err
	}
	if gp == nil {
		if r.Applier != nil {
			if err := r.renderer().deleteDeployment(ctx, ma); err != nil {
				return subreconcilers.Outcome{}, err
			}
		}
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "PolicyNotFound", Message: "GuardrailPolicy " + g.PolicyRef + " not found"}, nil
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
			Message: "GuardrailPolicy " + g.PolicyRef + " requests fields this build cannot enforce: " + strings.Join(unsupported, "; "),
		}, nil
	}

	switch guardianModeFor(ma, true, gp) {
	case guardianSidecar:
		if r.Applier != nil {
			if err := r.renderer().deleteDeployment(ctx, ma); err != nil {
				return subreconcilers.Outcome{}, err
			}
		}
		return r.sidecarOutcome(ctx, ma)
	case guardianDeployment:
		if r.Applier == nil {
			return subreconcilers.Outcome{}, fmt.Errorf("GuardrailReconciler: Applier is required to run a guardian Deployment")
		}
		ready, msg, err := r.renderer().ensureDeployment(ctx, ma, gp)
		if err != nil {
			return subreconcilers.Outcome{}, err
		}
		if ready {
			return subreconcilers.Reconciled("GuardianDeploymentReady"), nil
		}
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "GuardianDeploymentNotReady", Message: msg}, nil
	default:
		// Sandboxed on a shared warm pool: its fixed template carries no guardian.
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "SharedPoolUnguarded",
			Message: "shared warm pool " + ma.Spec.Sandbox.WarmPool + " runs a fixed template with no guardian; leave sandbox.warmPool empty for the per-agent pool"}, nil
	}
}

// sidecarOutcome verifies the guardian container is in the agent's own SandboxTemplate — the
// sandbox facet injects it (reconcileGuardian), this facet reports it — so GuardrailReady is
// never True on the strength of a resolved policy alone.
func (r *GuardrailReconciler) sidecarOutcome(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	template := &unstructured.Unstructured{}
	template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.TemplateName(ma)}, template); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "SidecarMissing",
				Message: "the agent's SandboxTemplate does not exist yet"}, nil
		}
		return subreconcilers.Outcome{}, err
	}
	containers, _, _ := unstructured.NestedSlice(template.Object, "spec", "podTemplate", "spec", "containers")
	for _, c := range containers {
		if m, ok := c.(map[string]any); ok && m["name"] == intuticshim.SidecarContainerName {
			return subreconcilers.Reconciled("SidecarInjected"), nil
		}
	}
	return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "SidecarMissing",
		Message: "the agent's SandboxTemplate has no guardian container yet"}, nil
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
func unsupportedFields(gp *platformv1beta1.GuardrailPolicy) []string {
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

func (r *GuardrailReconciler) Teardown(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	// The sidecar-shape objects (ConfigMap, key Secret) are owned by the ManagedAgent and
	// garbage-collected with it; the Deployment shape's objects are too, but are deleted
	// here as well so a teardown is complete the moment it returns.
	if r.Applier == nil {
		return nil
	}
	return r.renderer().deleteDeployment(ctx, ma)
}
