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
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/guardrails"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/harness"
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
	// Defaults are the chart's Presidio and nemo-shim endpoints a policy may leave implicit.
	Defaults intuticshim.Defaults
	// DecisionLogURL: see guardianRenderer.DecisionLogURL.
	DecisionLogURL string
}

// guardrailDisabledValue is GuardrailSpec.DLP/PromptInjection's "off" enum value.
const guardrailDisabledValue = "none"

var _ subreconcilers.SubReconciler = (*GuardrailReconciler)(nil)

func (r *GuardrailReconciler) Name() string { return facetGuardrail }

func (r *GuardrailReconciler) ConditionType() string {
	return platformv1beta1.ConditionGuardrailReady
}

func (r *GuardrailReconciler) renderer() guardianRenderer {
	return guardianRenderer{Client: r.Client, Applier: r.Applier, LiteLLM: r.LiteLLM, DecisionLogURL: r.DecisionLogURL,
		LiteLLMBaseURL: r.LiteLLMBaseURL, GuardianImage: r.GuardianImage, SystemNamespace: r.SystemNamespace,
		Defaults: r.Defaults,
		CallerNamespaces: []string{
			SubstrateOptions{Namespace: r.SubstrateNamespace}.namespace(),
			KagentOptions{Namespace: r.KagentNamespace}.namespace(),
		}}
}

func (r *GuardrailReconciler) Reconcile(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	g := ma.Spec.Guardrails
	// A vendor-hosted model's gateway runs whatever the policy inspects: it holds the credential.
	if (g.DLP == "" || g.DLP == guardrailDisabledValue) && (g.PromptInjection == "" || g.PromptInjection == guardrailDisabledValue) && !isVendorModel(ma) {
		return subreconcilers.NotRequested("GuardrailsDisabled"), nil
	}
	if isExternal(ma) {
		return r.reconcileExternal(ctx, ma)
	}
	if r.LiteLLM == nil && !isVendorModel(ma) {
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
	cfg, err := r.renderer().config(ma, gp)
	if err != nil {
		return subreconcilers.Outcome{}, err
	}
	if o, ok, err := policyUnenforceable(ctx, r.Client, ma, gp, cfg); err != nil || ok {
		return o, err
	}

	egress := intuticshim.EgressRequested(cfg)
	switch guardianModeFor(ma, true, gp) {
	case guardianSidecar:
		if r.Applier == nil {
			return r.sidecarOutcome(ctx, ma)
		}
		if !egress {
			if err := r.renderer().deleteDeployment(ctx, ma); err != nil {
				return subreconcilers.Outcome{}, err
			}
			return r.sidecarOutcome(ctx, ma)
		}
		// The model leg is the sidecar; tool-call egress goes through a per-agent gateway
		// pod, because a pod-level NetworkPolicy cannot tell the harness container from a
		// sidecar — only a separate pod can be the namespace's one door out.
		ready, msg, err := r.renderer().ensureDeployment(ctx, ma, gp, false, true)
		if o, ok := modelTargetOutcome(err); ok {
			return o, nil
		}
		if err != nil {
			return subreconcilers.Outcome{}, err
		}
		if !ready {
			return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "EgressGatewayNotReady", Message: msg}, nil
		}
		return r.sidecarOutcome(ctx, ma)
	case guardianVendor:
		return r.reconcileVendorGateway(ctx, ma, gp)
	case guardianDeployment:
		if r.Applier == nil {
			return subreconcilers.Outcome{}, fmt.Errorf("GuardrailReconciler: Applier is required to run a guardian Deployment")
		}
		ready, msg, err := r.renderer().ensureDeployment(ctx, ma, gp, true, egress)
		if o, ok := modelTargetOutcome(err); ok {
			return o, nil
		}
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

// reconcileVendorGateway runs a vendor-hosted model's egress gateway alone: the harness calls the
// vendor through it, and it holds the vendor's credential.
func (r *GuardrailReconciler) reconcileVendorGateway(ctx context.Context, ma *platformv1beta1.ManagedAgent, gp *platformv1beta1.GuardrailPolicy) (subreconcilers.Outcome, error) {
	if r.Applier == nil {
		return subreconcilers.Outcome{}, fmt.Errorf("GuardrailReconciler: Applier is required to run a vendor agent's egress gateway")
	}
	ready, msg, err := r.renderer().ensureDeployment(ctx, ma, gp, false, true)
	if o, ok := modelTargetOutcome(err); ok {
		return o, nil
	}
	if err != nil {
		return subreconcilers.Outcome{}, err
	}
	if !ready {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "EgressGatewayNotReady", Message: msg}, nil
	}
	return subreconcilers.Reconciled("VendorEgressGatewayReady"), nil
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

// unenforceableFields reports what in cfg (the policy after platform defaults and the
// agent's inline overrides) this guardian cannot enforce, each a real capability boundary:
//   - dlp.pii needs a Presidio analyzer+anonymizer (the guardian delegates PII detection to
//     them): set providerConfig["presidio.analyzerUrl"/"presidio.anonymizerUrl"] or turn on
//     guardrails.presidio in the chart, which hands the operator PRESIDIO_*_URL defaults.
//   - promptInjection needs the nemo-shim detector the same way (guardrails.nemo / NEMO_SHIM_URL).
//
// Egress used to be listed here; since Slice A3 the guardian's egress gateway runs for every
// agent whose config asks for one (see guardian.go).
func unenforceableFields(cfg intuticshim.Config) []string {
	var unenforceable []string
	if cfg.DLP.PII && (cfg.Presidio.AnalyzerURL == "" || cfg.Presidio.AnonymizerURL == "") {
		unenforceable = append(unenforceable, "dlp.pii (no Presidio analyzer/anonymizer configured: set providerConfig presidio.analyzerUrl and presidio.anonymizerUrl, or enable guardrails.presidio in the chart)")
	}
	if cfg.PromptInjection.Enabled && cfg.Nemo.ShimURL == "" {
		unenforceable = append(unenforceable, "promptInjection.enabled (no nemo-shim configured: set providerConfig nemo.shimUrl, or enable guardrails.nemo in the chart)")
	}
	return unenforceable
}

// policyUnenforceable is the not-ready outcome when gp cannot be enforced for ma as configured
// (cfg is gp after the platform defaults and the agent's overrides): its provider is not
// registered in this operator, cannot govern the agent's calls (intuticProxyProblem), or the
// policy asks for fields this install cannot enforce.
func policyUnenforceable(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent, gp *platformv1beta1.GuardrailPolicy, cfg intuticshim.Config) (subreconcilers.Outcome, bool, error) {
	if _, ok := guardrails.Get(gp.Spec.Provider); !ok {
		return subreconcilers.Outcome{
			Status: metav1.ConditionFalse, Reason: "ProviderNotRegistered",
			Message: "guardrail provider " + gp.Spec.Provider + " is not registered in this operator build",
		}, true, nil
	}
	reason, msg, err := intuticProxyProblem(ctx, c, ma, gp)
	if err != nil {
		return subreconcilers.Outcome{}, false, err
	}
	if reason != "" {
		// A SOPs ConfigMap created later is seen on the next look.
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reason, Message: msg, RequeueAfter: time.Minute}, true, nil
	}
	if unenforceable := unenforceableFields(cfg); len(unenforceable) > 0 {
		return subreconcilers.Outcome{
			Status: metav1.ConditionFalse, Reason: "UnsupportedField",
			Message: "GuardrailPolicy " + gp.Name + " requests fields this install cannot enforce: " + strings.Join(unenforceable, "; "),
		}, true, nil
	}
	return subreconcilers.Outcome{}, false, nil
}

// intuticProxyProblem is why gp's Intutic proxy cannot govern ma's model calls, as a condition
// reason and message, or "" when it can (or gp is another provider's):
//   - SOPsNotFound: the policy's sopsConfigMapRef names no ConfigMap in its namespace;
//   - VendorModelUnsupported: a vendor-hosted model, whose calls go to the vendor;
//   - ModelAPIUnsupported: the agent's harness class calls a model API the proxy does not serve
//     under the agent's model name. The Gemini API it does not serve at all; Anthropic's
//     Messages only for a model whose name contains "claude"; OpenAI's Responses only for one
//     whose name does not (3.0.5 translates that call to Messages without its input).
func intuticProxyProblem(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent, gp *platformv1beta1.GuardrailPolicy) (reason, message string, err error) {
	if gp.Spec.Provider != intuticshim.IntuticProxyProviderName {
		return "", "", nil
	}
	if gp.Spec.Intutic != nil && gp.Spec.Intutic.SOPsConfigMapRef != "" {
		cm := &corev1.ConfigMap{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: gp.Namespace, Name: gp.Spec.Intutic.SOPsConfigMapRef}, cm); apierrors.IsNotFound(err) {
			return "SOPsNotFound", fmt.Sprintf("GuardrailPolicy %s names the SOPs ConfigMap %s, which does not exist", gp.Name, gp.Spec.Intutic.SOPsConfigMapRef), nil
		} else if err != nil {
			return "", "", fmt.Errorf("reading SOPs ConfigMap %s: %w", gp.Spec.Intutic.SOPsConfigMapRef, err)
		}
	}
	if isVendorModel(ma) {
		return "VendorModelUnsupported", "a vendor-hosted model's calls go to the vendor through the egress gateway, not through the Intutic proxy, so it cannot govern them: use provider intutic (docs/guides/intutic.md)", nil
	}
	if !harness.UsesClass(ma.Spec.Harness.Type) {
		return "", "", nil
	}
	class := &platformv1beta1.HarnessClass{}
	if err := c.Get(ctx, client.ObjectKey{Name: harness.ClassName(ma.Spec.Harness.Type)}, class); err != nil {
		return "", "", client.IgnoreNotFound(err) // a missing class is the harness facet's to report
	}
	claude := strings.Contains(strings.ToLower(ma.Spec.Model.Model), "claude")
	unsupported := func(why string) (string, string, error) {
		return "ModelAPIUnsupported", fmt.Sprintf("harness class %s calls %s, so the Intutic proxy cannot govern this agent's model calls (docs/guides/intutic.md)", class.Name, why), nil
	}
	switch class.Spec.Capabilities.ModelAPI {
	case "gemini":
		return unsupported("the Gemini API, which the Intutic proxy does not serve")
	case "anthropic":
		if !claude {
			return unsupported(fmt.Sprintf("Anthropic's Messages API, which the Intutic proxy serves only for a model whose name contains \"claude\" (model %q)", ma.Spec.Model.Model))
		}
	case "responses":
		if claude {
			return unsupported(fmt.Sprintf("OpenAI's Responses API, which the Intutic proxy cannot serve for a Claude model (model %q): it translates the call to Messages without its input", ma.Spec.Model.Model))
		}
	}
	return "", "", nil
}

func (r *GuardrailReconciler) Teardown(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	// The sidecar-shape objects (ConfigMap, key Secret) are owned by the ManagedAgent and
	// garbage-collected with it; the Deployment shape's objects are too, but are deleted
	// here as well so a teardown is complete the moment it returns.
	if r.Applier == nil {
		return nil
	}
	return r.renderer().deleteDeployment(ctx, ma)
}
