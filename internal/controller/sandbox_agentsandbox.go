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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/harness"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/modelvendor"
	"github.com/intutic/agent-idp/pkg/sandbox"
)

// ttlFieldManager is a field manager distinct from platformv1beta1.FieldManager, owning
// only SandboxClaim.spec.lifecycle.shutdownTime/shutdownPolicy. Bootstrapping or refreshing
// the TTL deadline through a separate field manager means it never conflicts with (or gets
// silently reset forward by) the main claim Apply's ownership of warmPoolRef/
// additionalPodMetadata — see pkg/sandbox.BuildClaim's doc.
const ttlFieldManager = "agentidp-ttl"

// hibernationFieldManager owns exactly Sandbox.spec.operatingMode (spec.sandbox.hibernation=
// Suspend). Its own manager for the same reason as ttlFieldManager: the Sandbox is the claim
// controller's object, and a partial apply under the shared manager would claim the whole
// spec and strip what it omits (see ssa.go's doc).
const hibernationFieldManager = "agentidp-hibernation"

// Sandbox facet condition reasons for a suspended sandbox. The phase machine maps
// reasonSandboxSuspended and reasonSandboxResuming to phase Hibernated rather than Failed.
const (
	reasonSandboxSuspended = "SandboxSuspended"
	reasonSandboxResuming  = "SandboxResuming"
	// reasonSandboxSnapshotting: past the idle deadline, checkpointing before suspending.
	// The pod keeps serving meanwhile (postCheckpoint: resume), so the facet stays True.
	reasonSandboxSnapshotting = "SandboxSnapshotting"
)

// SandboxMemory condition reasons (sandbox.hibernation=Snapshot).
const (
	reasonMemorySnapshotted = "Snapshotted"
	reasonMemoryRestored    = "Restored"
	reasonMemoryColdStarted = "ColdStarted"
	reasonMemoryUnavailable = "SnapshotUnavailable"
	reasonMemoryFailed      = "SnapshotFailed"
)

// snapshotTimeout bounds a checkpoint: past it the sandbox suspends without its memory rather
// than stay awake (and billed) for a snapshot that is not coming.
const snapshotTimeout = 10 * time.Minute

// defaultSandboxTTL applies when ManagedAgent.spec.sandbox.ttlSeconds is 0. The CRD defaults
// the field to 1800 (the same value), so this is reached only for objects admitted without
// defaulting or with an explicit 0; Go's int32 zero value makes "unset" and "explicitly 0"
// indistinguishable at this layer anyway, so both read as "use the platform default" rather
// than "never expire."
const defaultSandboxTTL = 30 * time.Minute

// +kubebuilder:rbac:groups=extensions.agents.x-k8s.io,resources=sandboxtemplates;sandboxwarmpools;sandboxclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agents.x-k8s.io,resources=sandboxes,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=node.k8s.io,resources=runtimeclasses,verbs=get;list;watch
// Read uncached, as unstructured (no informers): a Sandbox's pod, and GKE's snapshot objects.
// +kubebuilder:rbac:groups=podsnapshot.gke.io,resources=podsnapshotpolicies,verbs=get;create;patch
// +kubebuilder:rbac:groups=podsnapshot.gke.io,resources=podsnapshotmanualtriggers,verbs=get;list;create
// +kubebuilder:rbac:groups=podsnapshot.gke.io,resources=podsnapshots,verbs=get;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get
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
	// RuntimeClassNames maps sandbox.runtime values to this cluster's RuntimeClass names (a GKE
	// cluster reserves "gvisor" for GKE Sandbox nodes, so a lane without them maps it elsewhere).
	RuntimeClassNames map[string]string
	// SnapshotStorageConfig names the cluster's PodSnapshotStorageConfig (the chart's
	// sandboxSnapshots values). Empty, or a cluster serving no podsnapshot.gke.io API, and a
	// sandbox.hibernation=Snapshot agent suspends without its memory, and says so.
	SnapshotStorageConfig string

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
	// GuardianDefaults fill the Presidio/nemo-shim endpoints a policy leaves implicit.
	GuardianDefaults intuticshim.Defaults
	// DecisionLogURL: see guardianRenderer.DecisionLogURL.
	DecisionLogURL string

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
	// resolving tools for the sandbox template's env.
	KagentAPI kagent.API

	// SessionRouterAddr is the host:port of the gateway's session router (M5b) — the HTTP
	// reverse proxy next to the ext-proc that sends each request to its own session's
	// sandbox. Required for sandbox.scope=session agents: without it there is no way to reach
	// a per-session pod through the gateway, so the facet reports that instead of claiming.
	SessionRouterAddr string

	// Activity anchors the idle deadline of a sandbox that suspends instead of deleting
	// (spec.sandbox.hibernation=Suspend): ttlSeconds after the agent's last activity. Nil
	// counts only the sandbox's own creation and resume times.
	Activity ActivityProvider
	// Now is the clock the idle deadline is judged against; nil is time.Now (tests set it).
	Now func() time.Time
}

func (r *SandboxReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

var _ subreconcilers.SubReconciler = (*SandboxReconciler)(nil)

func (r *SandboxReconciler) Name() string { return facetSandbox }

func (r *SandboxReconciler) ConditionType() string {
	return platformv1beta1.ConditionSandboxReady
}

func (r *SandboxReconciler) Reconcile(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	if isExternal(ma) {
		return subreconcilers.NotRequested(reasonExternalHarness), nil
	}
	if !ma.Spec.Sandbox.IsEnabled() {
		return subreconcilers.NotRequested("SandboxDisabled"), nil
	}
	class, classOutcome, err := agentSandboxClass(ctx, r.Client, ma)
	if err != nil || classOutcome != nil {
		return ptrOutcome(classOutcome), err
	}

	// A shared warm pool's template is fixed across every agent claiming from it, so it gets
	// none of this agent's wiring (guardian, TOOL_* env, command, env, system message).
	// Admission refuses a spec that asks for any of it with a shared pool, and requires the
	// agent's image to be the one the pool runs, so nothing the author wrote is dropped here.
	warmPoolName := ma.Spec.Sandbox.WarmPool
	templateHash := ""
	if warmPoolName == "" {
		hc, missing, err := resolveHarnessContainer(ctx, r.Client, ma)
		if err != nil {
			return subreconcilers.Outcome{}, err
		}
		if missing != nil {
			return *missing, nil
		}
		warmPoolName, templateHash, err = r.reconcileAutoPool(ctx, ma, hc, class)
		if o, ok := modelTargetOutcome(err); ok {
			return o, nil
		}
		if err != nil {
			return subreconcilers.Outcome{}, err
		}
	} else {
		// A shared pool's template belongs to whoever runs the pool; claims still follow it
		// when it changes, like a per-agent pool's do.
		var err error
		if templateHash, err = poolTemplateHash(ctx, r.Client, ma.Namespace, warmPoolName); err != nil {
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
	if templateHash != "" {
		// agent-sandbox creates a claim's Sandbox from the template once and never rolls it
		// onto a changed template; the claim carries the hash it was created from, and a
		// changed hash (a new image, a tool bound after the sandbox started, a model change)
		// recreates the claim — and with it the Sandbox and, for hibernation=Suspend, its
		// workspace volume. Claims from before this stamp existed are adopted as they are.
		desired.SetAnnotations(map[string]string{platformv1beta1.AnnotationSandboxTemplateHash: templateHash})
		current, stale, err := staleClaim(ctx, r.Client, desired, templateHash)
		if err != nil {
			return subreconcilers.Outcome{}, err
		}
		if stale {
			// A snapshotted process would wake with its old configuration: GKE's restore
			// match ignores environment variables (found on the lane), and the model, tools
			// and system message all reach the harness as env. Dropping the agent's snapshots
			// makes the recreated sandbox start fresh on the new template.
			if err := r.deleteSnapshots(ctx, ma); err != nil {
				return subreconcilers.Outcome{}, err
			}
			if err := r.Client.Delete(ctx, current); err != nil && !apierrors.IsNotFound(err) {
				return subreconcilers.Outcome{}, fmt.Errorf("recreating SandboxClaim for the changed template: %w", err)
			}
			return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reasonSandboxRecreating, Message: sandboxRecreatingMessage}, nil
		}
	}
	if err := r.Applier.Apply(ctx, desired, ma); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("applying SandboxClaim: %w", err)
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(sandbox.SandboxClaimGVK)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(desired), live); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("reading back SandboxClaim: %w", err)
	}

	if ma.Spec.Sandbox.SuspendsOnIdle() {
		return r.reconcileSuspend(ctx, ma, live)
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
// owns outright and returns the pool's name for the caller's claim to reference, plus the hash
// of the template's spec (what a claim's Sandbox is created from).
//
// With an agent-sandbox SandboxClass (class, nil otherwise) the pod runs under the class's
// RuntimeClass, as written; without one, sandbox.runtime names it through RuntimeClassNames.
func (r *SandboxReconciler) reconcileAutoPool(ctx context.Context, ma *platformv1beta1.ManagedAgent, hc harness.Container,
	class *platformv1beta1.SandboxClass) (string, string, error) {
	guardian, err := r.reconcileGuardian(ctx, ma)
	if err != nil {
		return "", "", fmt.Errorf("reconciling guardian sidecar: %w", err)
	}
	// With a guardian the harness calls the router through the sidecar; without one it calls
	// the upstream directly (the operator's override, or a self-hosted pool's own endpoint).
	routed := guardian != nil
	target, err := resolveModelTarget(ctx, r.Client, routed, ma, r.BaseURLOverride)
	if err != nil {
		return "", "", err
	}
	modelBaseURL := target.DirectBaseURL
	modelName := target.name(routed)
	switch {
	case guardian != nil && guardian.Vendor != nil:
		// The vendor's own API, through the egress gateway, for a harness that calls it; a vendor
		// CLI goes to the vendor's hosts as it always does.
		v, _ := modelvendor.Lookup(ma.Spec.Model.Vendor.Name)
		modelBaseURL, modelName = v.BaseURL, ma.Spec.Model.Model
	case routed:
		modelBaseURL = fmt.Sprintf("http://localhost:%d/v1", intuticshim.SidecarPort)
	}

	resolvedTools, err := resolveAgentTools(ctx, r.Client, r.KagentAPI, ma)
	if err != nil {
		return "", "", fmt.Errorf("resolving tools: %w", err)
	}

	template, err := sandbox.BuildSandboxTemplate(
		ma, hc, modelBaseURL, modelName, ma.Namespace, r.kagentNamespace(), r.systemNamespace(), guardian, envTools(resolvedTools), r.a2aURL(ma),
		r.SystemIngressPodSelectors)
	if err != nil {
		return "", "", fmt.Errorf("building SandboxTemplate: %w", err)
	}
	if class != nil {
		if err := unstructured.SetNestedField(template.Object, class.Spec.AgentSandbox.RuntimeClassName, "spec", "podTemplate", "spec", "runtimeClassName"); err != nil {
			return "", "", fmt.Errorf("setting runtimeClassName: %w", err)
		}
	} else if name, _, _ := unstructured.NestedString(template.Object, "spec", "podTemplate", "spec", "runtimeClassName"); r.RuntimeClassNames[name] != "" {
		if err := unstructured.SetNestedField(template.Object, r.RuntimeClassNames[name], "spec", "podTemplate", "spec", "runtimeClassName"); err != nil {
			return "", "", fmt.Errorf("mapping runtimeClassName: %w", err)
		}
	}
	// The hash rides on the template too, so the session broker can stamp session claims
	// with the one this reconcile applied (poolTemplateHash) and roll them when it changes.
	hash := templateSpecHash(template)
	template.SetAnnotations(map[string]string{platformv1beta1.AnnotationSandboxTemplateHash: hash})
	if err := r.Applier.Apply(ctx, template, ma); err != nil {
		return "", "", fmt.Errorf("applying SandboxTemplate: %w", err)
	}

	pool, err := sandbox.BuildWarmPool(ma)
	if err != nil {
		return "", "", fmt.Errorf("building SandboxWarmPool: %w", err)
	}
	if err := r.Applier.Apply(ctx, pool, ma); err != nil {
		return "", "", fmt.Errorf("applying SandboxWarmPool: %w", err)
	}

	return sandbox.WarmPoolName(ma), hash, nil
}

// guardianConfigMapName is the ConfigMap name reconcileGuardian renders guardian.yaml into.

const (
	// reasonSandboxRecreating is SandboxReady's reason while a claim made from an older
	// template is deleted so the next reconcile recreates it from the current one.
	reasonSandboxRecreating  = "SandboxRecreating"
	sandboxRecreatingMessage = "the sandbox template changed (image, command, env, tools, model or policy); the claim is recreated from it"
)

// staleClaim reads the live claim desired names and reports whether it was created from a
// template other than hash. A claim without the hash annotation predates the stamp and is
// adopted as it is; a missing claim is not stale.
func staleClaim(ctx context.Context, c client.Reader, desired *unstructured.Unstructured, hash string) (*unstructured.Unstructured, bool, error) {
	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(sandbox.SandboxClaimGVK)
	switch err := c.Get(ctx, client.ObjectKeyFromObject(desired), current); {
	case apierrors.IsNotFound(err):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("reading SandboxClaim: %w", err)
	}
	have := current.GetAnnotations()[platformv1beta1.AnnotationSandboxTemplateHash]
	return current, have != "" && have != hash, nil
}

// poolTemplateHash returns the hash of the template a warm pool's claims are created from: the
// one the sandbox reconciler stamped on a per-agent pool's template, or, for a shared pool
// whose template nobody here stamps, the hash of its live spec (stable between reads, since
// only the pool's owner changes it). Empty, without an error, while the pool or its template
// does not exist yet: a claim can be made before them (agent-sandbox waits for the pool), and
// it takes the hash on a later pass, from the template its Sandbox is then made from.
func poolTemplateHash(ctx context.Context, c client.Reader, namespace, pool string) (string, error) {
	p := &unstructured.Unstructured{}
	p.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: pool}, p); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("reading SandboxWarmPool %s: %w", pool, err)
	}
	name, _, _ := unstructured.NestedString(p.Object, "spec", "sandboxTemplateRef", "name")
	t := &unstructured.Unstructured{}
	t.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, t); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("reading SandboxTemplate %s of pool %s: %w", name, pool, err)
	}
	if hash := t.GetAnnotations()[platformv1beta1.AnnotationSandboxTemplateHash]; hash != "" {
		return hash, nil
	}
	return templateSpecHash(t), nil
}

// templateSpecHash hashes a SandboxTemplate's spec — the pod template, service flag and
// network policy a claim's Sandbox is created from.
func templateSpecHash(template *unstructured.Unstructured) string {
	spec, _, _ := unstructured.NestedMap(template.Object, "spec")
	raw, err := json.Marshal(spec)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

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
	if r.LiteLLM == nil && !isVendorModel(ma) {
		return nil, nil
	}
	gp, err := resolveGuardianPolicy(ctx, r.Client, ma)
	if err != nil || gp == nil {
		return nil, nil //nolint:nilerr // missing GuardrailPolicy is a warning, not a reconcile error — see the doc above
	}
	g := guardianRenderer{Client: r.Client, Applier: r.Applier, LiteLLM: r.LiteLLM,
		LiteLLMBaseURL: r.LiteLLMBaseURL, GuardianImage: r.GuardianImage, SystemNamespace: r.SystemNamespace,
		Defaults: r.GuardianDefaults, DecisionLogURL: r.DecisionLogURL}
	configMap, keySecret, err := g.renderConfig(ctx, ma, gp)
	if err != nil {
		return nil, err
	}
	hooks, err := classIntuticHooks(ctx, r.Client, ma)
	if err != nil {
		return nil, err
	}
	return g.options(ma, gp, intuticProxyFor(ma, gp), hooks, configMap, keySecret), nil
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

// reconcileSuspend is the agent-scoped path for spec.sandbox.hibernation=Suspend. The claim
// carries no lifecycle (a shutdownTime would delete the Sandbox); instead the idle deadline is
// ttlSeconds after the latest of the Sandbox's creation, the agent's sessions' activity and the
// gateway's last-activity stamp on the agent, recomputed every pass and mirrored to
// status.sandboxTTLDeadline. Past
// it, the Sandbox is set operatingMode=Suspended (pod gone, Service and workspace PVC kept) and
// the facet reports False/SandboxSuspended — phase Hibernated. Activity newer than the
// suspension sets it Running again (False/SandboxResuming until the claim is Ready).
func (r *SandboxReconciler) reconcileSuspend(ctx context.Context, ma *platformv1beta1.ManagedAgent, claim *unstructured.Unstructured) (subreconcilers.Outcome, error) {
	sandboxName, ok := sandbox.ClaimSandboxName(claim)
	if !ok {
		ma.Status.SandboxTTLDeadline = nil
		_, msg := sandbox.ClaimReady(claim)
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "SandboxClaimNotReady", Message: msg}, nil
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(sandbox.SandboxGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandboxName}, live); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("reading Sandbox %s: %w", sandboxName, err)
	}

	now := r.now()
	lastActivity := live.GetCreationTimestamp().Time
	if r.Activity != nil {
		if a := r.Activity.Activity(ma); a.LastActivity != nil && a.LastActivity.After(lastActivity) {
			lastActivity = a.LastActivity.Time
		}
	}
	// The gateway stamps every request for a suspending agent (GatewayExtProcWaker): the
	// signal that keeps a busy agent awake and wakes a suspended one.
	if stamp, err := time.Parse(time.RFC3339, ma.Annotations[platformv1beta1.AnnotationLastActivity]); err == nil && stamp.After(lastActivity) {
		lastActivity = stamp
	}
	ttl := time.Duration(ma.Spec.Sandbox.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = defaultSandboxTTL
	}

	setMode := func(mode string) error {
		return r.Client.Patch(ctx, sandbox.BuildOperatingModePatch(ma.Namespace, sandboxName, mode), client.Apply, //nolint:staticcheck // see Applier.Apply
			client.FieldOwner(hibernationFieldManager), client.ForceOwnership)
	}

	if sandbox.SandboxOperatingMode(live) == sandbox.OperatingModeSuspended {
		ma.Status.SandboxTTLDeadline = nil
		suspendedAt, settled := sandbox.SandboxSuspendedSince(live)
		if settled && lastActivity.After(suspendedAt) {
			if err := setMode(sandbox.OperatingModeRunning); err != nil {
				return subreconcilers.Outcome{}, fmt.Errorf("resuming Sandbox %s: %w", sandboxName, err)
			}
			return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reasonSandboxResuming,
				Message: "sandbox resuming from hibernation on a request at " + lastActivity.UTC().Format(time.RFC3339)}, nil
		}
		if ready, _ := sandbox.ClaimReady(claim); ready && !settled {
			// Told to suspend, not yet acted on by the claim controller: still Ready.
			return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reasonSandboxResuming, Message: "sandbox suspension in progress"}, nil
		}
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reasonSandboxSuspended,
			Message: fmt.Sprintf("sandbox suspended since %s after %s idle; the next request through the gateway resumes it",
				suspendedAt.UTC().Format(time.RFC3339), ttl)}, nil
	}

	deadline := metav1.NewTime(lastActivity.Add(ttl))
	ma.Status.SandboxTTLDeadline = &deadline
	ready, msg := sandbox.ClaimReady(claim)
	if !ready {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "SandboxClaimNotReady", Message: msg}, nil
	}
	if ma.Spec.Sandbox.Hibernation == platformv1beta1.SandboxHibernationSnapshot {
		if err := r.reportRestore(ctx, ma, sandboxName); err != nil {
			return subreconcilers.Outcome{}, err
		}
	}
	if now.After(deadline.Time) {
		if ma.Spec.Sandbox.Hibernation == platformv1beta1.SandboxHibernationSnapshot {
			done, err := r.snapshotBeforeSuspend(ctx, ma, sandboxName, lastActivity)
			if err != nil {
				return subreconcilers.Outcome{}, err
			}
			if !done {
				return subreconcilers.Outcome{Status: metav1.ConditionTrue, Reason: reasonSandboxSnapshotting,
					Message: fmt.Sprintf("sandbox idle since %s; checkpointing its memory before suspending it", lastActivity.UTC().Format(time.RFC3339))}, nil
			}
		}
		if err := setMode(sandbox.OperatingModeSuspended); err != nil {
			return subreconcilers.Outcome{}, fmt.Errorf("suspending Sandbox %s: %w", sandboxName, err)
		}
		ma.Status.SandboxTTLDeadline = nil
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reasonSandboxSuspended,
			Message: fmt.Sprintf("sandbox idle since %s, suspending; the next request through the gateway resumes it", lastActivity.UTC().Format(time.RFC3339))}, nil
	}
	if err := r.resolveEndpoint(ctx, ma, claim); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("resolving Sandbox endpoint: %w", err)
	}
	return subreconcilers.Reconciled("SandboxClaimReady"), nil
}

// snapshotBeforeSuspend checkpoints an idle sandbox=Snapshot agent's pod and reports whether
// it may be suspended now: once its snapshot is Ready, when snapshots are unavailable here, or
// when the checkpoint failed or timed out (then without its memory — and with the sandbox's
// older snapshots deleted, so the resume cold-starts instead of waking into a stale process
// beside a newer workspace). One trigger per idle period: its name carries the period's last
// activity, so a request mid-checkpoint starts a new period and the stale trigger is dropped.
func (r *SandboxReconciler) snapshotBeforeSuspend(ctx context.Context, ma *platformv1beta1.ManagedAgent, sandboxName string, idleSince time.Time) (bool, error) {
	if !r.snapshotsAvailable() {
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionSandboxMemory, metav1.ConditionFalse, reasonMemoryUnavailable,
			"this cluster serves no GKE Pod Snapshots (or the chart's sandboxSnapshots are off): the sandbox suspends like hibernation=Suspend, keeping its workspace but not its memory")
		return true, nil
	}
	if rc, kata, err := r.runsUnderKata(ctx, ma); err != nil {
		return false, err
	} else if kata {
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionSandboxMemory, metav1.ConditionFalse, reasonMemoryUnavailable,
			"the sandbox runs under Kata (RuntimeClass "+rc+"), and GKE Pod Snapshots checkpoint gVisor sandboxes only: it suspends like hibernation=Suspend, keeping its workspace but not its memory")
		return true, nil
	}
	if err := r.Client.Patch(ctx, sandbox.BuildPodSnapshotPolicy(ma.Namespace, r.SnapshotStorageConfig), client.Apply, //nolint:staticcheck // see Applier.Apply
		client.FieldOwner(hibernationFieldManager), client.ForceOwnership); err != nil {
		return false, fmt.Errorf("applying PodSnapshotPolicy: %w", err)
	}
	triggers := &unstructured.UnstructuredList{}
	triggers.SetGroupVersionKind(sandbox.PodSnapshotManualTriggerGVK)
	if err := r.Client.List(ctx, triggers, client.InNamespace(ma.Namespace), client.MatchingLabels{platformv1beta1.LabelAgent: ma.Name}); err != nil {
		return false, fmt.Errorf("listing PodSnapshotManualTriggers: %w", err)
	}
	name := snapshotTriggerName(sandboxName, idleSince)
	var trigger *unstructured.Unstructured
	var earlier []string // the snapshots of this sandbox's previous pauses
	for i := range triggers.Items {
		t := &triggers.Items[i]
		if t.GetName() == name {
			trigger = t
			continue
		}
		if snap, ok := sandbox.TriggerSnapshotName(t); ok {
			earlier = append(earlier, snap)
		}
	}
	if trigger == nil {
		trigger = sandbox.BuildManualTrigger(ma.Namespace, name, sandboxName, map[string]string{platformv1beta1.LabelAgent: ma.Name})
		if err := controllerutil.SetOwnerReference(ma, trigger, r.Client.Scheme()); err != nil {
			return false, err
		}
		if err := r.Client.Create(ctx, trigger); err != nil && !apierrors.IsAlreadyExists(err) {
			return false, fmt.Errorf("creating PodSnapshotManualTrigger %s: %w", name, err)
		}
		return false, nil
	}
	if snap, ok := sandbox.TriggerSnapshotName(trigger); ok {
		ps := &unstructured.Unstructured{}
		ps.SetGroupVersionKind(sandbox.PodSnapshotGVK)
		switch err := r.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: snap}, ps); {
		case err == nil && sandbox.PodSnapshotReady(ps):
			setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionSandboxMemory, metav1.ConditionTrue, reasonMemorySnapshotted,
				fmt.Sprintf("memory snapshot %s taken after %s idle; the resumed sandbox is restored from it", snap, r.now().Sub(idleSince).Round(time.Second)))
			return true, nil
		case err != nil && !apierrors.IsNotFound(err):
			return false, fmt.Errorf("reading PodSnapshot %s: %w", snap, err)
		}
	}
	if r.now().Sub(trigger.GetCreationTimestamp().Time) < snapshotTimeout {
		return false, nil
	}
	for _, snap := range earlier {
		ps := &unstructured.Unstructured{}
		ps.SetGroupVersionKind(sandbox.PodSnapshotGVK)
		ps.SetNamespace(ma.Namespace)
		ps.SetName(snap)
		if err := r.Client.Delete(ctx, ps); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("deleting stale PodSnapshot %s: %w", snap, err)
		}
	}
	setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionSandboxMemory, metav1.ConditionFalse, reasonMemoryFailed,
		fmt.Sprintf("no Ready snapshot %s after trigger %s; suspended without its memory, and the sandbox's older snapshots were deleted so it does not wake into a stale one", snapshotTimeout, name))
	return true, nil
}

// reportRestore settles SandboxMemory after a snapshotted sandbox resumes: once its new pod is
// Ready, GKE either restored it (the pod's PodRestored condition) or found no matching snapshot
// and started it fresh — silently, so this is where that becomes visible.
func (r *SandboxReconciler) reportRestore(ctx context.Context, ma *platformv1beta1.ManagedAgent, sandboxName string) error {
	if conditionReason(ma.Status.Conditions, platformv1beta1.ConditionSandboxMemory) != reasonMemorySnapshotted {
		return nil
	}
	// Unstructured, so the read is not served from (and does not start) a cluster-wide Pod cache.
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Pod"))
	pod := &corev1.Pod{}
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandboxName}, live)
	if err == nil {
		err = runtime.DefaultUnstructuredConverter.FromUnstructured(live.Object, pod)
	}
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("reading the sandbox's pod %s: %w", sandboxName, err)
	case !podReady(pod):
		return nil
	case sandbox.PodRestored(pod):
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionSandboxMemory, metav1.ConditionTrue, reasonMemoryRestored,
			"the sandbox resumed from its memory snapshot: processes, memory and root filesystem as they were when it was suspended")
	default:
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionSandboxMemory, metav1.ConditionFalse, reasonMemoryColdStarted,
			"the sandbox resumed without its memory: no Ready snapshot matched the new pod, so GKE started it fresh (the template changed, which drops the agent's snapshots so the new configuration takes effect; or a snapshot expired or was deleted; or the node series or GKE Sandbox version changed); the workspace volume is intact")
	}
	return nil
}

// runsUnderKata reports whether ma's sandbox pod runs under a Kata RuntimeClass (a handler named
// kata*, the definition pkg/harness/conformance uses), and that RuntimeClass's name.
func (r *SandboxReconciler) runsUnderKata(ctx context.Context, ma *platformv1beta1.ManagedAgent) (string, bool, error) {
	name := ma.Spec.Sandbox.Runtime
	if mapped := r.RuntimeClassNames[name]; mapped != "" {
		name = mapped
	}
	if ma.Spec.Sandbox.ClassName != "" {
		class := &platformv1beta1.SandboxClass{}
		if err := r.Client.Get(ctx, client.ObjectKey{Name: ma.Spec.Sandbox.ClassName}, class); err != nil {
			return "", false, client.IgnoreNotFound(err)
		}
		if class.Spec.AgentSandbox == nil {
			return "", false, nil
		}
		name = class.Spec.AgentSandbox.RuntimeClassName
	}
	if name == "" {
		return "", false, nil
	}
	rc := &nodev1.RuntimeClass{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: name}, rc); err != nil {
		return "", false, client.IgnoreNotFound(err)
	}
	return name, strings.HasPrefix(rc.Handler, "kata"), nil
}

func (r *SandboxReconciler) snapshotsAvailable() bool {
	if r.SnapshotStorageConfig == "" {
		return false
	}
	_, err := r.Client.RESTMapper().RESTMapping(sandbox.PodSnapshotManualTriggerGVK.GroupKind(), sandbox.PodSnapshotManualTriggerGVK.Version)
	return err == nil
}

// deleteSnapshots deletes the memory images a hibernation=Snapshot agent's triggers created
// (GKE deletes their Cloud Storage objects with them). Explicitly, not by owner reference: GKE's
// admission policy lets only its own controller modify a PodSnapshot (found on the lane), and
// the triggers that name them are garbage-collected with the agent, so this runs first.
func (r *SandboxReconciler) deleteSnapshots(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	if ma.Spec.Sandbox.Hibernation != platformv1beta1.SandboxHibernationSnapshot || !r.snapshotsAvailable() {
		return nil
	}
	triggers := &unstructured.UnstructuredList{}
	triggers.SetGroupVersionKind(sandbox.PodSnapshotManualTriggerGVK)
	if err := r.Client.List(ctx, triggers, client.InNamespace(ma.Namespace), client.MatchingLabels{platformv1beta1.LabelAgent: ma.Name}); err != nil {
		return fmt.Errorf("listing PodSnapshotManualTriggers: %w", err)
	}
	for i := range triggers.Items {
		snap, ok := sandbox.TriggerSnapshotName(&triggers.Items[i])
		if !ok {
			continue
		}
		ps := &unstructured.Unstructured{}
		ps.SetGroupVersionKind(sandbox.PodSnapshotGVK)
		ps.SetNamespace(ma.Namespace)
		ps.SetName(snap)
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, ps)); err != nil {
			return fmt.Errorf("deleting PodSnapshot %s: %w", snap, err)
		}
	}
	return nil
}

// snapshotTriggerName is one idle period's trigger: the Sandbox (truncated to keep the name
// within 63 characters) and the period's last activity.
func snapshotTriggerName(sandboxName string, idleSince time.Time) string {
	return fmt.Sprintf("%.40s-hib-%d", sandboxName, idleSince.Unix())
}

func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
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
	ma.Status.Endpoint = fmt.Sprintf("http://%s:%d%s", fqdn, harnessA2APort(ctx, r.Client, ma), harness.TasksPath)
	return nil
}

func (r *SandboxReconciler) Teardown(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	if !ma.Spec.Sandbox.IsEnabled() {
		return nil
	}
	if err := r.deleteSnapshots(ctx, ma); err != nil {
		return err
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
