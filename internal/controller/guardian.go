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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/harness"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/netpolicy"
	"github.com/intutic/agent-idp/pkg/providerrouter"
	"github.com/intutic/agent-idp/pkg/sandbox"
)

// The guardian is the one process that holds an agent's model credential (its LiteLLM
// virtual key) and enforces its GuardrailPolicy on every model call: DLP redaction, the
// loop-burn and error-rate breakers, holds for approval. Where it runs depends on where the
// agent runs:
//
//   - sandboxed on the per-agent pool: a sidecar in the sandbox pod (pkg/sandbox.applyGuardian,
//     rendered by SandboxReconciler.reconcileGuardian). The harness talks to localhost:4000.
//   - kagent-routed (Declarative, or a byo Harness on kagent 1.0): a per-agent Deployment
//     `<agent>-guardian` plus Service in the agent's namespace (this file). The ModelConfig's
//     baseUrl is the Service and its apiKeySecret a placeholder, so neither kagent's pod nor a
//     Substrate actor ever holds the real key — the guardian swaps it in.
//   - sandboxed on a shared warm pool: nowhere. The pool's template is fixed; admission denies
//     guardrails with a shared pool (Slice A2), and a legacy object reports SharedPoolUnguarded.
//   - a vendor-hosted model (spec.model.backend Vendor): no model proxy, as the harness calls the
//     vendor itself; the per-agent Deployment runs the egress gateway alone, which intercepts
//     the vendor's hosts and holds the vendor's credential (vendor.go).
//
// guardianModeFor decides among these from the spec alone, so the model facet (which points the
// ModelConfig at the guardian) and the guardrail facet (which runs it) always agree.
type guardianMode int

const (
	guardianNone guardianMode = iota
	guardianSidecar
	guardianDeployment
	guardianVendor
)

// guardianModeFor is the pure part of the decision: liteLLMConfigured is whether the operator
// has a LiteLLM to hold a key for (nil client → no guardian anywhere, the pre-M7 shape), gp is
// the resolved GuardrailPolicy or nil when it does not exist (no policy → nothing to enforce
// → no guardian; the guardrail facet reports PolicyNotFound).
func guardianModeFor(ma *platformv1beta1.ManagedAgent, liteLLMConfigured bool, gp *platformv1beta1.GuardrailPolicy) guardianMode {
	if gp == nil || ma.Spec.Guardrails.PolicyRef == "" {
		return guardianNone
	}
	if isVendorModel(ma) {
		// No LiteLLM key to hold: the vendor's credential is the gateway's.
		if ma.Spec.Sandbox.IsEnabled() && ma.Spec.Sandbox.WarmPool == "" {
			return guardianVendor
		}
		return guardianNone
	}
	if !liteLLMConfigured {
		return guardianNone
	}
	switch {
	case ma.Spec.Sandbox.IsEnabled() && ma.Spec.Sandbox.WarmPool == "":
		return guardianSidecar
	case ma.Spec.Sandbox.IsEnabled():
		return guardianNone
	default:
		return guardianDeployment
	}
}

// resolveGuardianPolicy reads ma's GuardrailPolicy; nil, nil when it does not exist.
func resolveGuardianPolicy(ctx context.Context, c client.Client, ma *platformv1beta1.ManagedAgent) (*platformv1beta1.GuardrailPolicy, error) {
	if ma.Spec.Guardrails.PolicyRef == "" {
		return nil, nil
	}
	gp := &platformv1beta1.GuardrailPolicy{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ma.Spec.Guardrails.PolicyRef}, gp); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return gp, nil
}

// guardianServiceName is the per-agent guardian Deployment's and Service's name.
func guardianServiceName(ma *platformv1beta1.ManagedAgent) string { return ma.Name + "-guardian" }

// guardianPlaceholderSecretName names the Secret a guardian-fronted ModelConfig references
// instead of a real key. Its value is not a credential: the guardian overwrites the
// Authorization header of every forwarded request with the LiteLLM virtual key it holds.
func guardianPlaceholderSecretName(ma *platformv1beta1.ManagedAgent) string {
	return ma.Name + "-guardian-placeholder"
}

// guardianPlaceholderValue is what a kagent pod or Substrate actor presents to the guardian.
const guardianPlaceholderValue = "guardian-holds-the-credential"

// GuardianProxyURL is the OpenAI-compatible base URL of ma's guardian Service, in the shape
// kagent's ModelConfig.baseUrl wants (a join base with the /v1 suffix).
func GuardianProxyURL(ma *platformv1beta1.ManagedAgent) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/v1", guardianServiceName(ma), ma.Namespace, intuticshim.SidecarPort)
}

// GuardianEgressURL is the HTTP CONNECT proxy address of ma's guardian egress gateway.
func GuardianEgressURL(ma *platformv1beta1.ManagedAgent) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", guardianServiceName(ma), ma.Namespace, intuticshim.EgressPort)
}

// egressRequestedFor reports whether ma's policy or inline fields ask for tool-call egress
// through the guardian gateway — a spec-only view of intuticshim.EgressRequested that every
// facet can compute without the platform defaults.
func egressRequestedFor(ma *platformv1beta1.ManagedAgent, gp *platformv1beta1.GuardrailPolicy) bool {
	if gp == nil {
		return false
	}
	return len(ma.Spec.Guardrails.EgressAllowlist) > 0 || len(gp.Spec.Egress.Allow) > 0 || gp.Spec.Egress.DefaultPolicy == "allow"
}

// guardianRenderer holds what both guardian shapes need: the config ConfigMap and the LiteLLM
// virtual key Secret. Lifted out of SandboxReconciler.reconcileGuardian so the Deployment path
// renders the identical config and key.
type guardianRenderer struct {
	Client  client.Client
	Applier *Applier
	LiteLLM *litellm.Client
	// LiteLLMBaseURL is LiteLLM's /v1-suffixed endpoint (the kagent convention); the guardian's
	// own upstream drops the suffix because it forwards paths verbatim.
	LiteLLMBaseURL string
	GuardianImage  string
	// SystemNamespace is where the approvals API runs.
	SystemNamespace string
	// CallerNamespaces are the namespaces a guardian's model calls arrive from besides the
	// agent's own: Substrate's (its egress gateway carries every actor's call) and kagent's.
	CallerNamespaces []string
	// Defaults fill the Presidio/nemo-shim endpoints a policy leaves implicit.
	Defaults intuticshim.Defaults
	// DecisionLogURL is usage-ingest's decision endpoint every guardian posts its decisions
	// to (Slice G); empty when metering is off.
	DecisionLogURL string
}

// config is the guardian.yaml an agent runs under: gp mapped, the platform defaults filled in,
// the agent's inline guardrail fields layered on top.
func (g guardianRenderer) config(ma *platformv1beta1.ManagedAgent, gp *platformv1beta1.GuardrailPolicy) (intuticshim.Config, error) {
	cfg, err := intuticshim.MapPolicyWithDefaults(*gp, g.Defaults)
	if err != nil {
		return cfg, fmt.Errorf("mapping GuardrailPolicy %q: %w", gp.Name, err)
	}
	cfg = cfg.ApplyAgentOverrides(ma.Spec.Guardrails)
	// Both facets render this ConfigMap, so the rule is a pure function of the agent: a
	// kagent-routed agent talks to its guardian with its session's key as bearer
	// (ModelConfig.tokenPassthrough), which the guardian must let through.
	cfg.PassthroughBearer = !ma.Spec.Sandbox.IsEnabled()
	cfg.PlaceholderBearer = guardianPlaceholderValue
	return cfg, nil
}

// renderConfig SSA-applies guardian.yaml for gp into ma's guardian ConfigMap and ensures ma's
// LiteLLM virtual key exists in a Secret, returning both names. For a vendor-hosted model there
// is no key: the config carries the vendor, the vendor's hosts join the allowlist, and ma's CA is
// made sure of instead.
func (g guardianRenderer) renderConfig(ctx context.Context, ma *platformv1beta1.ManagedAgent, gp *platformv1beta1.GuardrailPolicy) (configMap, keySecret string, err error) {
	cfg, err := g.config(ma, gp)
	if err != nil {
		return "", "", err
	}
	// The guardian names models for the Intutic proxy only when it forwards to one.
	ip, err := intuticProxyFor(ctx, g.Client, ma, gp)
	if err != nil {
		return "", "", err
	}
	cfg.Intutic = ip != nil
	vendor := isVendorModel(ma)
	var denied error
	if vendor {
		if err := vendorCredentialPresent(ctx, g.Client, ma); err != nil {
			return "", "", err
		}
		// A provider policy that denies the vendor (now, or after a Tenant's residency changed)
		// takes it out of the gateway's config: its hosts are neither intercepted nor allowed.
		decision, err := providerrouter.CheckAgent(ctx, g.Client, ma, "")
		if err != nil {
			return "", "", fmt.Errorf("checking model provider policy: %w", err)
		}
		if decision.Allowed {
			if cfg.Vendor, err = vendorGatewayConfig(ctx, g.Client, g.systemNamespace(), ma); err != nil {
				return "", "", err
			}
			cfg.Egress.Allow = append(cfg.Egress.Allow, cfg.Vendor.Hosts...)
			if err := g.ensureEgressCA(ctx, ma, cfg.Vendor.Hosts); err != nil {
				return "", "", err
			}
		} else {
			denied = &modelTargetError{Reason: reasonProviderPolicyDenied, Message: decision.Reason}
		}
	}
	raw, err := cfg.MarshalYAML()
	if err != nil {
		return "", "", err
	}
	cm := &corev1.ConfigMap{
		// TypeMeta must be set explicitly: an SSA Patch body IS the serialized object, so a
		// typed object with an empty Kind/APIVersion sends an invalid patch.
		TypeMeta:   metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: guardianConfigMapName(ma), Namespace: ma.Namespace},
		Data:       map[string]string{intuticshim.ConfigFileName: string(raw)},
	}
	// SSA converges the data on every reconcile, so a GuardrailPolicy edit propagates without
	// tracking a resourceVersion, and guardian hot-reloads the mounted file.
	if err := g.Applier.Apply(ctx, cm, ma); err != nil {
		return "", "", fmt.Errorf("applying guardian config: %w", err)
	}
	if vendor {
		return cm.Name, "", denied
	}
	// The guardian fronts the router, so the key is scoped to the router model — for a
	// self-hosted agent that is its pool's registered name, and a pool not yet Serving or
	// registered surfaces here as a modelTargetError the facets report as a condition.
	target, err := resolveModelTarget(ctx, g.Client, true, ma, "")
	if err != nil {
		return "", "", err
	}
	secret, err := ensureLiteLLMVirtualKeySecret(ctx, g.Client, g.Applier.Scheme, g.LiteLLM, ma, target.RouterModelName, nil)
	if err != nil {
		return "", "", fmt.Errorf("ensuring LiteLLM virtual key: %w", err)
	}
	return cm.Name, secret, nil
}

// options is the sidecar/Deployment-neutral part of the guardian's wiring; ip, when set, is the
// Intutic proxy in front of the router (intuticProxyFor).
func (g guardianRenderer) options(ma *platformv1beta1.ManagedAgent, gp *platformv1beta1.GuardrailPolicy, ip *intuticshim.IntuticProxy, configMap, keySecret string) *sandbox.GuardianOptions {
	provider := &intuticshim.Intutic{Image: g.GuardianImage}
	opts := &sandbox.GuardianOptions{
		Container: provider.RenderSidecar(*gp),
		// guardian forwards request paths verbatim and the callers already send "/v1/...", so
		// its upstream is LiteLLM's bare origin — the "/v1" is LiteLLMBaseURL's kagent
		// convention (a join base) and would double here. Found live on kind.
		UpstreamBaseURL:          strings.TrimSuffix(g.LiteLLMBaseURL, "/v1"),
		UpstreamAPIKeySecretName: keySecret,
		ConfigMapName:            configMap,
		Namespace:                ma.Namespace,
		AgentName:                ma.Name,
		ApprovalsAPIURL:          approvalsAPIURL(g.systemNamespace()),
		DecisionLogURL:           g.DecisionLogURL,
		Tenant:                   ma.Spec.TenantRef,
	}
	if egressRequestedFor(ma, gp) || isVendorModel(ma) {
		opts.EgressProxyURL = GuardianEgressURL(ma)
	}
	if isVendorModel(ma) {
		opts.Vendor = &sandbox.VendorOptions{CACertConfigMap: egressCACertConfigMapName(ma), CACertKey: egressCACertKey}
	}
	sops := ""
	if gp.Spec.Intutic != nil {
		sops = gp.Spec.Intutic.SOPsConfigMapRef
	}
	gates := intuticGatesFor(gp)
	if ip != nil {
		opts.Intutic = &sandbox.IntuticOptions{Container: ip.RenderProxyContainer(intuticshim.IntuticRelayURL), SOPsConfigMap: sops}
		if gates != nil {
			// The gates hold review_before: and closed_lanes: calls before they run; the proxy's
			// own check of them, after, could not see the approval.
			opts.Intutic.Container.Env = append(opts.Intutic.Container.Env, corev1.EnvVar{Name: "INTUTIC_HOLDS_AT_GATES", Value: "1"})
		}
	}
	if gates != nil {
		// The gates' control plane is the guardian: the sidecar beside them, or, with none in a
		// vendor-hosted agent's sandbox, its egress gateway.
		controlPlane := fmt.Sprintf("http://127.0.0.1:%d", intuticshim.SidecarPort)
		if isVendorModel(ma) {
			controlPlane = GuardianEgressURL(ma)
		}
		opts.Gates = &sandbox.IntuticGatesOptions{Container: gates.RenderGatesContainer(controlPlane), SOPsConfigMap: sops}
	}
	return opts
}

// intuticGatesFor is the registered intutic-proxy provider when gp asks for its tool-call gates
// and the provider can run them (its gates image is set), else nil.
func intuticGatesFor(gp *platformv1beta1.GuardrailPolicy) *intuticshim.IntuticProxy {
	ip := intuticProxyProvider(gp)
	if ip == nil || gp.Spec.Intutic == nil || !gp.Spec.Intutic.ToolGates || ip.GatesImage == "" {
		return nil
	}
	return ip
}

// intuticProxyFor is the Intutic proxy that governs ma's model calls under gp: the registered
// intutic-proxy provider, or nil when gp names another provider or ma's calls never reach the
// proxy. A vendor-hosted model's go to the vendor, and the proxy does not serve the Gemini API;
// the policy's tool gates govern such an agent instead (intuticProxyProblem).
func intuticProxyFor(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent, gp *platformv1beta1.GuardrailPolicy) (*intuticshim.IntuticProxy, error) {
	ip := intuticProxyProvider(gp)
	if ip == nil || isVendorModel(ma) {
		return nil, nil
	}
	api, err := classModelAPI(ctx, c, ma)
	if err != nil || api == harnessModelAPIGemini {
		return nil, err
	}
	return ip, nil
}

// harnessModelAPIGemini is HarnessClass capabilities.modelAPI for a class calling the Gemini API.
const harnessModelAPIGemini = "gemini"

// classModelAPI is the model API ma's harness class calls (capabilities.modelAPI), "" for the
// default (Chat Completions), a harness with no class, or a class not found: the harness facet
// reports that.
func classModelAPI(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) (string, error) {
	if !harness.UsesClass(ma.Spec.Harness.Type) {
		return "", nil
	}
	class := &platformv1beta1.HarnessClass{}
	if err := c.Get(ctx, client.ObjectKey{Name: harness.ClassName(ma.Spec.Harness.Type)}, class); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	return class.Spec.Capabilities.ModelAPI, nil
}

// intuticProxyProvider is the registered intutic-proxy provider when gp names it, else nil. Its
// registration (cmd/main.go, INTUTIC_PROXY_IMAGE) carries the image; an unregistered provider is
// what the guardrail facet reports as ProviderNotRegistered.
func intuticProxyProvider(gp *platformv1beta1.GuardrailPolicy) *intuticshim.IntuticProxy {
	if gp == nil || gp.Spec.Provider != intuticshim.IntuticProxyProviderName {
		return nil
	}
	f, ok := guardrails.Get(gp.Spec.Provider)
	if !ok {
		return nil
	}
	ip, _ := f().(*intuticshim.IntuticProxy)
	return ip
}

func (g guardianRenderer) systemNamespace() string {
	if g.SystemNamespace != "" {
		return g.SystemNamespace
	}
	return defaultSystemNamespace
}

// ensureDeployment renders the per-agent guardian Deployment, Service, NetworkPolicy and
// placeholder Secret and reports whether the Deployment has an available replica. withProxy
// puts the model proxy in the pod (the kagent-routed shape; a sandboxed agent has it as a
// sidecar instead) and withEgress the egress gateway (whenever the policy asks for egress).
func (g guardianRenderer) ensureDeployment(ctx context.Context, ma *platformv1beta1.ManagedAgent, gp *platformv1beta1.GuardrailPolicy, withProxy, withEgress bool) (ready bool, message string, err error) {
	configMap, keySecret, err := g.renderConfig(ctx, ma, gp)
	if err != nil {
		return false, "", err
	}
	ip, err := intuticProxyFor(ctx, g.Client, ma, gp)
	if err != nil {
		return false, "", err
	}
	opts := g.options(ma, gp, ip, configMap, keySecret)
	objects := []client.Object{
		buildGuardianDeployment(ma, opts, g.GuardianImage, withProxy, withEgress),
		buildGuardianService(ma),
		buildGuardianPlaceholderSecret(ma),
		netpolicy.BuildGuardianNetworkPolicy(ma.Namespace, ma.Name, g.systemNamespace(), withEgress, g.CallerNamespaces...),
	}
	for _, obj := range objects {
		if err := g.Applier.Apply(ctx, obj, ma); err != nil {
			return false, "", fmt.Errorf("applying guardian %s %s: %w", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName(), err)
		}
	}
	live := &appsv1.Deployment{}
	if err := g.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: guardianServiceName(ma)}, live); err != nil {
		return false, "", fmt.Errorf("reading back guardian Deployment: %w", err)
	}
	if live.Status.AvailableReplicas > 0 {
		return true, "", nil
	}
	return false, fmt.Sprintf("Deployment %s has no available replica yet", live.Name), nil
}

// deleteDeployment removes the Deployment-mode objects; a no-op when they do not exist. Owner
// references garbage-collect them with the agent, so this covers an agent that changed
// shape (became sandboxed, dropped its policy) while it lives on.
func (g guardianRenderer) deleteDeployment(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	objects := []client.Object{
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: guardianServiceName(ma), Namespace: ma.Namespace}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: guardianServiceName(ma), Namespace: ma.Namespace}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: guardianPlaceholderSecretName(ma), Namespace: ma.Namespace}},
		netpolicy.BuildGuardianNetworkPolicy(ma.Namespace, ma.Name, g.systemNamespace(), false, g.CallerNamespaces...),
	}
	for _, obj := range objects {
		if err := g.Client.Delete(ctx, obj); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("deleting guardian %T %s: %w", obj, obj.GetName(), err)
		}
	}
	return nil
}

// buildGuardianDeployment is the per-agent guardian pod: one replica carrying the model proxy
// (withProxy: the same container the sidecar path injects, RenderSidecar + GuardianEnv) and/or
// the egress gateway (withEgress: RenderEgressContainer, reading the same mounted config).
// Labels: GuardianPodLabels for the Service and NetworkPolicy, inject-guardian so the chart's
// approvals-API policy admits it like a sidecar.
func buildGuardianDeployment(ma *platformv1beta1.ManagedAgent, opts *sandbox.GuardianOptions, image string, withProxy, withEgress bool) *appsv1.Deployment {
	// Modest and fixed: guardians are streaming proxies with a regex scanner; a per-agent pod
	// must stay cheap because there is one per guarded agent.
	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
	}
	var containers []corev1.Container
	volumes := []corev1.Volume{{
		Name: intuticshim.ConfigVolumeName,
		VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: opts.ConfigMapName},
		}},
	}}
	if withProxy {
		c := opts.Container
		c.RestartPolicy = nil // the Always restart policy is a sidecar (init container) construct
		c.Env = append(c.Env, sandbox.GuardianEnv(opts)...)
		c.ReadinessProbe = &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(intuticshim.SidecarPort)}},
			PeriodSeconds: 5,
		}
		c.Resources = resources
		containers = append(containers, c)
		intuticContainers, intuticVolumes := sandbox.IntuticPodParts(opts)
		for _, ic := range intuticContainers {
			ic.ReadinessProbe = &corev1.Probe{
				ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt32(intuticshim.IntuticProxyPort)}},
				PeriodSeconds: 5,
			}
			containers = append(containers, ic)
		}
		volumes = append(volumes, intuticVolumes...)
	}
	if withEgress {
		c := (&intuticshim.Intutic{Image: image}).RenderEgressContainer()
		c.ReadinessProbe = &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(intuticshim.EgressPort)}},
			PeriodSeconds: 5,
		}
		c.Resources = resources
		if isVendorModel(ma) {
			pod := corev1.PodSpec{Volumes: volumes}
			withVendorMounts(&c, &pod, ma, guardianIdentity{namespace: opts.Namespace, agent: opts.AgentName, tenant: opts.Tenant,
				approvalsURL: opts.ApprovalsAPIURL, decisionLogURL: opts.DecisionLogURL})
			volumes = pod.Volumes
		}
		containers = append(containers, c)
	}
	labels := netpolicy.GuardianPodLabels(ma.Name)
	labels[platformv1beta1.LabelInjectGuardian] = "true"
	labels[platformv1beta1.LabelManaged] = "true"
	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{Kind: "Deployment", APIVersion: "apps/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: guardianServiceName(ma), Namespace: ma.Namespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: netpolicy.GuardianPodLabels(ma.Name)},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: ptr.To(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: containers,
					Volumes:    volumes,
				},
			},
		},
	}
}

func buildGuardianService(ma *platformv1beta1.ManagedAgent) *corev1.Service {
	return &corev1.Service{
		TypeMeta:   metav1.TypeMeta{Kind: "Service", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: guardianServiceName(ma), Namespace: ma.Namespace, Labels: map[string]string{platformv1beta1.LabelAgent: ma.Name}},
		Spec: corev1.ServiceSpec{
			Selector: netpolicy.GuardianPodLabels(ma.Name),
			Ports: []corev1.ServicePort{
				{Name: "proxy", Port: intuticshim.SidecarPort, TargetPort: intstr.FromInt32(intuticshim.SidecarPort), Protocol: corev1.ProtocolTCP},
				{Name: "egress", Port: intuticshim.EgressPort, TargetPort: intstr.FromInt32(intuticshim.EgressPort), Protocol: corev1.ProtocolTCP},
			},
		},
	}
}

func buildGuardianPlaceholderSecret(ma *platformv1beta1.ManagedAgent) *corev1.Secret {
	return &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{Kind: "Secret", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: guardianPlaceholderSecretName(ma), Namespace: ma.Namespace, Labels: map[string]string{platformv1beta1.LabelAgent: ma.Name}},
		StringData: map[string]string{kagent.APIKeySecretKey: guardianPlaceholderValue},
	}
}
