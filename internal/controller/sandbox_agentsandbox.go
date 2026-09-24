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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/harness"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/sandbox"
)

// ttlFieldManager is a field manager distinct from platformv1beta1.FieldManager, owning
// only SandboxClaim.spec.lifecycle.shutdownTime/shutdownPolicy. Bootstrapping or refreshing
// the TTL deadline through a separate field manager means it never conflicts with (or gets
// silently reset forward by) the main claim Apply's ownership of warmPoolRef/
// additionalPodMetadata — see pkg/sandbox.BuildClaim's doc.
const ttlFieldManager = "agentidp-ttl"

// defaultSandboxTTL applies when ManagedAgent.spec.sandbox.ttlSeconds is 0. Its kubebuilder
// marker carries no default (unlike most optional fields here), and Go's int32 zero value
// makes "unset" and "explicitly 0" indistinguishable at this layer anyway, so both read as
// "use the platform default" rather than "never expire." A CRD-level default matching this
// constant is a reasonable follow-up once real usage data shows what operators actually want.
const defaultSandboxTTL = 30 * time.Minute

// +kubebuilder:rbac:groups=extensions.agents.x-k8s.io,resources=sandboxtemplates;sandboxwarmpools;sandboxclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agents.x-k8s.io,resources=sandboxes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete

// SandboxReconciler implements the sandbox sub-reconciler for ManagedAgent.spec.sandbox by
// claiming an agent-sandbox Sandbox — against a shared, pre-provisioned SandboxWarmPool when
// ma.Spec.Sandbox.WarmPool is set (the common case after defaulting), or an auto-created,
// per-agent SandboxTemplate/SandboxWarmPool when it's left empty (the Custom-harness
// cold-start fallback — see the ManagedAgent defaulting webhook and
// pkg/sandbox.BuildSandboxTemplate's doc for why Custom harnesses can't share a pool).
type SandboxReconciler struct {
	Client  client.Client
	Applier *Applier

	// BaseURLOverride is threaded into the auto-created per-agent SandboxTemplate's harness
	// env, mirroring KagentModelReconciler's field of the same name/purpose.
	BaseURLOverride string

	// KagentNamespace and SystemNamespace are the two in-cluster namespaces a sandboxed
	// harness's NetworkPolicy allows egress to — see pkg/sandbox.BuildNetworkPolicy's doc.
	// Default to kagent.DefaultNamespace / platformv1beta1's operator namespace convention
	// when empty.
	KagentNamespace string
	SystemNamespace string

	// LiteLLM and LiteLLMBaseURL, when set, both route this agent's model traffic through
	// LiteLLM (mirroring KagentModelReconciler) AND, unlike that reconciler, inject the M6
	// guardian sidecar directly into the auto-created per-agent pod — see
	// reconcileAutoPool and pkg/sandbox.GuardianOptions' doc for why this adapter can do
	// that inline while the kagent-routed path cannot. Nil disables both: the harness talks
	// to BaseURLOverride directly, matching the pre-M6/M7 behavior.
	LiteLLM        *litellm.Client
	LiteLLMBaseURL string
	// GuardianImage is the guardian sidecar's image reference, passed to
	// intuticshim.Intutic.RenderSidecar. Empty uses that method's own default.
	GuardianImage string

	// GatewayName/GatewayNamespace, when both set, are threaded into the auto-created
	// per-agent SandboxTemplate's harness env as AGENTIDP_A2A_URL — see
	// KagentHarnessReconciler's field of the same name/purpose for the full doc.
	GatewayName      string
	GatewayNamespace string

	// SystemIngressPodSelectors are the pod label selectors, inside SystemNamespace, that a
	// sandboxed harness's NetworkPolicy admits ingress from: the gateway proxy and the ext-proc
	// (session router) pods — see pkg/sandbox.BuildNetworkPolicy. Empty admits the whole
	// system namespace (no gateway configured).
	SystemIngressPodSelectors []map[string]string

	// KagentAPI is the kagent API version RemoteMCPServer tool objects are read at when
	// resolving tools for the sandbox template's env (zero = v1alpha2).
	KagentAPI kagent.API

	// SessionRouterAddr is the host:port of the gateway's session router (M5b) — the HTTP
	// reverse proxy next to the ext-proc that sends each request to its own session's
	// sandbox. Required for sandbox.scope=session agents: without it there is no way to reach
	// a per-session pod through the gateway, so the facet reports that instead of claiming.
	SessionRouterAddr string
}

var _ subreconcilers.SubReconciler = (*SandboxReconciler)(nil)

func (r *SandboxReconciler) Name() string { return facetSandbox }

func (r *SandboxReconciler) ConditionType() string {
	return platformv1beta1.ConditionSandboxReady
}

func (r *SandboxReconciler) Reconcile(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	if !ma.Spec.Sandbox.Enabled {
		return subreconcilers.NotRequested("SandboxDisabled"), nil
	}

	// M13 scope boundary, documented rather than silently missed: ManagedAgentSpec.Tools
	// env-var wiring (reconcileAutoPool -> resolveAgentTools -> harness.BuildEnv) only
	// reaches agents on the per-agent cold-start pool below (empty WarmPool). A shared
	// warm pool's podTemplate is fixed across every agent claiming from it — there is no
	// per-claim override surface today — so an agent with spec.tools set AND an explicit
	// spec.sandbox.warmPool gets neither the tools nor an error; its ToolBinding(s) still
	// report Bound/CredentialReady correctly (that reconciliation is independent), but the
	// sandboxed harness process itself never receives the TOOL_*_URL/_TOKEN env vars.
	// Real per-claim tool injection needs either per-agent SandboxClaim overrides (not in
	// agent-sandbox v0.5.5's API) or moving tool wiring into the harness's own runtime
	// config-fetch path — tracked, not solved, in M13.
	warmPoolName := ma.Spec.Sandbox.WarmPool
	if warmPoolName == "" {
		var err error
		warmPoolName, err = r.reconcileAutoPool(ctx, ma)
		if err != nil {
			return subreconcilers.Outcome{}, err
		}
	}

	// M5b: with scope=session the agent owns the pool (and its template, guardian and tools
	// env) but no claim — AgentSessionReconciler claims one per session, and the gateway's
	// session router routes to it. No agent-level endpoint or TTL deadline exists either:
	// the per-session deadline is the real hibernation for these agents.
	if ma.Spec.Sandbox.SessionScoped() {
		ma.Status.SandboxTTLDeadline = nil
		if r.GatewayName == "" || r.SessionRouterAddr == "" {
			return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "SessionScopeRequiresGateway",
				Message: "sandbox.scope=session needs the agentgateway and its session router (SESSION_ROUTER_ADDR) to reach per-session pods"}, nil
		}
		return subreconcilers.Reconciled("SandboxClaimsPerSession"), nil
	}

	desired, err := sandbox.BuildClaim(ma, warmPoolName)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("building SandboxClaim: %w", err)
	}
	if err := r.Applier.Apply(ctx, desired, ma); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("applying SandboxClaim: %w", err)
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(sandbox.SandboxClaimGVK)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(desired), live); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("reading back SandboxClaim: %w", err)
	}

	deadline, err := r.reconcileTTL(ctx, ma, live)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("reconciling SandboxClaim TTL: %w", err)
	}
	ma.Status.SandboxTTLDeadline = deadline

	ready, msg := sandbox.ClaimReady(live)
	if !ready {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "SandboxClaimNotReady", Message: msg}, nil
	}

	if err := r.resolveEndpoint(ctx, ma, live); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("resolving Sandbox endpoint: %w", err)
	}
	return subreconcilers.Reconciled("SandboxClaimReady"), nil
}

// reconcileAutoPool applies the per-agent SandboxTemplate/SandboxWarmPool this ManagedAgent
// owns outright and returns the pool's name for the caller's claim to reference.
func (r *SandboxReconciler) reconcileAutoPool(ctx context.Context, ma *platformv1beta1.ManagedAgent) (string, error) {
	image := ma.Spec.Harness.Image
	if image == "" {
		return "", fmt.Errorf("sandbox.warmPool is empty and harness.image is unset: nothing to build a per-agent SandboxTemplate from")
	}

	modelBaseURL := r.BaseURLOverride
	guardian, err := r.reconcileGuardian(ctx, ma)
	if err != nil {
		return "", fmt.Errorf("reconciling guardian sidecar: %w", err)
	}
	if guardian != nil {
		modelBaseURL = fmt.Sprintf("http://localhost:%d/v1", intuticshim.SidecarPort)
	}

	resolvedTools, err := resolveAgentTools(ctx, r.Client, r.KagentAPI, ma)
	if err != nil {
		return "", fmt.Errorf("resolving tools: %w", err)
	}

	template, err := sandbox.BuildSandboxTemplate(
		ma, image, modelBaseURL, ma.Namespace, r.kagentNamespace(), r.systemNamespace(), guardian, envTools(resolvedTools), r.a2aURL(ma),
		r.SystemIngressPodSelectors)
	if err != nil {
		return "", fmt.Errorf("building SandboxTemplate: %w", err)
	}
	if err := r.Applier.Apply(ctx, template, ma); err != nil {
		return "", fmt.Errorf("applying SandboxTemplate: %w", err)
	}

	pool, err := sandbox.BuildWarmPool(ma)
	if err != nil {
		return "", fmt.Errorf("building SandboxWarmPool: %w", err)
	}
	if err := r.Applier.Apply(ctx, pool, ma); err != nil {
		return "", fmt.Errorf("applying SandboxWarmPool: %w", err)
	}

	return sandbox.WarmPoolName(ma), nil
}

// guardianConfigMapName is the ConfigMap name reconcileGuardian renders guardian.yaml into.
func guardianConfigMapName(ma *platformv1beta1.ManagedAgent) string {
	return ma.Name + "-guardian-config"
}

// reconcileGuardian resolves ma's GuardrailPolicy, provisions the LiteLLM virtual key
// guardian will hold, renders guardian.yaml into a ConfigMap, and returns the
// sandbox.GuardianOptions BuildSandboxTemplate needs to inject the sidecar — or nil if
// LiteLLM isn't configured or the policy can't be resolved. A missing GuardrailPolicy is
// treated the same way the M3 admission webhook treats it: a warning (skip injection, keep
// the sandbox otherwise Ready), not a hard failure — matching this codebase's established
// posture that a guardrail-provider gap is a platform installation issue, not proof this
// specific agent is unsafe to run.
func (r *SandboxReconciler) reconcileGuardian(ctx context.Context, ma *platformv1beta1.ManagedAgent) (*sandbox.GuardianOptions, error) {
	if r.LiteLLM == nil {
		return nil, nil
	}

	policyName := ma.Spec.Guardrails.PolicyRef
	if policyName == "" {
		return nil, nil
	}
	gp := &platformv1beta1.GuardrailPolicy{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: policyName}, gp); err != nil {
		return nil, nil //nolint:nilerr // missing GuardrailPolicy is a warning, not a reconcile error — see the doc above
	}

	cfg, err := intuticshim.MapPolicy(*gp)
	if err != nil {
		return nil, fmt.Errorf("mapping GuardrailPolicy %q: %w", policyName, err)
	}
	raw, err := cfg.MarshalYAML()
	if err != nil {
		return nil, err
	}

	configMap := &corev1.ConfigMap{
		// TypeMeta must be set explicitly: unlike Create (which resolves the GVK via the
		// scheme's RESTMapper), an SSA Patch body IS the serialized object, so a typed
		// object with an empty Kind/APIVersion sends an invalid patch ("invalid object
		// type: /, Kind=", caught by envtest) — unstructured objects never hit this
		// because SetGroupVersionKind is always called on them first.
		TypeMeta:   metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: guardianConfigMapName(ma), Namespace: ma.Namespace},
		Data:       map[string]string{intuticshim.ConfigFileName: string(raw)},
	}
	// SSA (via Applier), not Get-then-Update: this converges the ConfigMap's data on every
	// reconcile (so a GuardrailPolicy edit propagates without this reconciler needing to
	// track a resourceVersion) and works without a prior read, unlike a plain Update.
	if err := r.Applier.Apply(ctx, configMap, ma); err != nil {
		return nil, fmt.Errorf("applying guardian config: %w", err)
	}

	secretName, err := ensureLiteLLMVirtualKeySecret(ctx, r.Client, r.Applier.Scheme, r.LiteLLM, ma)
	if err != nil {
		return nil, fmt.Errorf("ensuring LiteLLM virtual key: %w", err)
	}

	provider := &intuticshim.Intutic{Image: r.GuardianImage}
	return &sandbox.GuardianOptions{
		Container: provider.RenderSidecar(*gp),
		// guardian.Proxy.forward preserves the incoming request path verbatim (it's a
		// path-preserving reverse proxy, not a path-joining HTTP client like kagent's) — and
		// the harness already sends "/v1/..." (AGENTIDP_MODEL_BASE_URL is
		// "http://localhost:4000/v1", see BuildSandboxTemplate). r.LiteLLMBaseURL carries its
		// own "/v1" suffix for the *other* consumer of this field, KagentModelReconciler,
		// which sets it as kagent's ModelConfig.baseUrl — a true join-base kagent's client
		// appends a bare "/chat/completions" onto. Forwarding that same "/v1"-suffixed value
		// here would double it ("/v1" + "/v1/chat/completions"), 404ing against LiteLLM — a
		// real bug caught live against the kind cluster, not by unit tests (which always
		// exercise NewProxy against a bare httptest.Server origin with no path suffix).
		UpstreamBaseURL:          strings.TrimSuffix(r.LiteLLMBaseURL, "/v1"),
		UpstreamAPIKeySecretName: secretName,
		ConfigMapName:            guardianConfigMapName(ma),
		Namespace:                ma.Namespace,
		AgentName:                ma.Name,
		ApprovalsAPIURL:          approvalsAPIURL(r.systemNamespace()),
	}, nil
}

// approvalsAPIURL is ApprovalsAPIServer's own in-cluster address (see that type's doc,
// internal/controller/approvalsapi.go) — the port is duplicated here rather than imported
// (both files are already in this same package, so this specific duplication is purely
// documentation-of-intent, not a real cross-package boundary) matching this codebase's
// established small-constant-duplication convention for names shared across layers that
// can't share an import (Go code <-> chart values <-> here <-> the guardian binary, which
// genuinely CAN'T import this package).
func approvalsAPIURL(systemNamespace string) string {
	return fmt.Sprintf("http://agentidp-approvals-api.%s.svc.cluster.local:%d", systemNamespace, ApprovalsAPIPort)
}

// reconcileTTL sets SandboxClaim.spec.lifecycle.shutdownTime exactly once, the first time
// this claim is observed without one, and returns the effective deadline (freshly bootstrapped
// or previously set) for the caller to mirror onto ma.Status.SandboxTTLDeadline. See the
// ttlFieldManager doc for why bootstrapping is a separate, narrowly-scoped Apply rather than
// part of BuildClaim's desired state. Refreshing the deadline on real activity is M9's
// concern (ActivityProvider is a no-op until then — see phase.go — so there is no real
// signal to refresh on yet).
func (r *SandboxReconciler) reconcileTTL(ctx context.Context, ma *platformv1beta1.ManagedAgent, live *unstructured.Unstructured) (*metav1.Time, error) {
	if existing, found, err := sandbox.ClaimShutdownTime(live); found {
		if err != nil {
			return nil, err
		}
		t := metav1.NewTime(existing)
		return &t, nil
	}

	ttl := time.Duration(ma.Spec.Sandbox.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = defaultSandboxTTL
	}
	deadline := time.Now().Add(ttl)

	patch, err := sandbox.BuildTTLPatch(ma, deadline)
	if err != nil {
		return nil, err
	}
	if err := r.Client.Patch(ctx, patch, client.Apply, //nolint:staticcheck // see Applier.Apply's identical rationale
		client.FieldOwner(ttlFieldManager), client.ForceOwnership); err != nil {
		return nil, err
	}
	t := metav1.NewTime(deadline)
	return &t, nil
}

// resolveEndpoint fetches the Sandbox live adopted or cold-created for claim and, once its
// headless Service FQDN is known, sets ma.Status.Endpoint to the harness HTTP contract's
// task endpoint on that Sandbox (see pkg/harness's contract doc). Unlike
// KagentHarnessReconciler, this is only called once the claim itself is Ready — a claim
// with no adopted Sandbox yet has nothing to resolve.
func (r *SandboxReconciler) resolveEndpoint(ctx context.Context, ma *platformv1beta1.ManagedAgent, claim *unstructured.Unstructured) error {
	sandboxName, ok := sandbox.ClaimSandboxName(claim)
	if !ok {
		return nil
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(sandbox.SandboxGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandboxName}, live); err != nil {
		return client.IgnoreNotFound(err)
	}

	fqdn, ok := sandbox.SandboxServiceFQDN(live)
	if !ok {
		return nil
	}
	ma.Status.Endpoint = fmt.Sprintf("http://%s:%d%s", fqdn, harness.Port, harness.TasksPath)
	return nil
}

func (r *SandboxReconciler) Teardown(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	if !ma.Spec.Sandbox.Enabled {
		return nil
	}

	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(sandbox.SandboxClaimGVK)
	claim.SetName(sandbox.ClaimName(ma))
	claim.SetNamespace(ma.Namespace)
	if err := client.IgnoreNotFound(r.Client.Delete(ctx, claim)); err != nil {
		return err
	}
	// M5b: per-session claims are owner-ref'd to their AgentSessions (themselves owned by
	// ma), so GC would get them eventually — but the pool and template below must outlive
	// every claim that adopted from them, or agent-sandbox wedges the claims' deletion.
	// Delete them explicitly first, by the agent label every session claim carries.
	claims := &unstructured.UnstructuredList{}
	claims.SetGroupVersionKind(sandbox.SandboxClaimGVK.GroupVersion().WithKind("SandboxClaimList"))
	if err := r.Client.List(ctx, claims, client.InNamespace(ma.Namespace), client.MatchingLabels{platformv1beta1.LabelAgent: ma.Name}); err != nil {
		return fmt.Errorf("listing session SandboxClaims: %w", err)
	}
	for i := range claims.Items {
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, &claims.Items[i])); err != nil {
			return err
		}
	}

	if ma.Spec.Sandbox.WarmPool != "" {
		return nil
	}

	pool := &unstructured.Unstructured{}
	pool.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
	pool.SetName(sandbox.WarmPoolName(ma))
	pool.SetNamespace(ma.Namespace)
	if err := client.IgnoreNotFound(r.Client.Delete(ctx, pool)); err != nil {
		return err
	}

	template := &unstructured.Unstructured{}
	template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
	template.SetName(sandbox.TemplateName(ma))
	template.SetNamespace(ma.Namespace)
	return client.IgnoreNotFound(r.Client.Delete(ctx, template))
}

func (r *SandboxReconciler) kagentNamespace() string {
	if r.KagentNamespace != "" {
		return r.KagentNamespace
	}
	return kagent.DefaultNamespace
}

func (r *SandboxReconciler) systemNamespace() string {
	if r.SystemNamespace != "" {
		return r.SystemNamespace
	}
	return defaultSystemNamespace
}

// a2aURL returns the AGENTIDP_A2A_URL value to inject into ma's harness container — see
// this type's GatewayName field doc.
func (r *SandboxReconciler) a2aURL(ma *platformv1beta1.ManagedAgent) string {
	if r.GatewayName == "" {
		return ""
	}
	return gateway.Endpoint(r.GatewayName, r.GatewayNamespace, ma.Namespace, ma.Name)
}

// defaultSystemNamespace is where this operator (and mockllm, in dev) is installed —
// matching hack/kind/bootstrap.sh's AGENTIDP_NAMESPACE convention. Becomes a Helm value
// once the chart lands (M11) rather than a hardcoded constant, matching kagent.DefaultNamespace's
// documented lifecycle.
const defaultSystemNamespace = "agentidp-system"
