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
	"net"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/harness"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/sandboxclass"
	"github.com/intutic/agent-idp/pkg/substrate"
)

// Sub-reconciler facet names, keying both SubReconcilers maps and the two order slices
// below. Named constants (rather than inline literals at every use site) so a typo in any
// one of the production/test call sites fails to compile instead of silently dropping a
// facet from the fan-out.
const (
	facetModel     = "model"
	facetHarness   = "harness"
	facetSandbox   = "sandbox"
	facetGuardrail = "guardrail"
	// facetGateway is the M15 agentgateway traffic-plane facet. It runs after
	// facetHarness/facetSandbox (needs their resolved ma.Status.Endpoint to know which
	// per-agent backend to front — see GatewayReconciler's doc) and after facetGuardrail
	// (ordering-only; no functional dependency between the two).
	facetGateway   = "gateway"
	facetNetwork   = "network"
	facetTelemetry = "telemetry"
)

// reconcileOrder is the forward fan-out order (LLD §2's pseudocode): model and harness
// first (the workload itself), then sandbox (needs the harness image), then guardrail and
// network (the protective layers, which need to know what they're protecting). gateway
// sits after guardrail — see facetGateway's doc for why it needs harness/sandbox to have
// already run.
var reconcileOrder = []string{facetModel, facetHarness, facetSandbox, facetGuardrail, facetGateway, facetNetwork, facetTelemetry}

// teardownOrder is deliberately NOT the reverse of reconcileOrder: the protective layers
// (guardrail, network) are removed LAST during deletion, so the workload is never briefly
// unprotected mid-teardown. gateway owns no resources that need protective-layer-style
// teardown ordering (see GatewayReconciler.Teardown's doc — ownerRef GC handles it), so it
// sits with the other non-protective facets. Telemetry has no owned resources to tear down
// but is included for symmetry/completeness with future implementations.
var teardownOrder = []string{facetGuardrail, facetNetwork, facetGateway, facetSandbox, facetHarness, facetModel, facetTelemetry}

// ManagedAgentReconciler reconciles a ManagedAgent object
type ManagedAgentReconciler struct {
	// OperatorVersion is this operator's version, recorded on every agent it reconciles locally:
	// on a member cluster that is how the hub learns what the cluster runs.
	OperatorVersion string
	// RuntimeClassNames: see SubReconcilerOptions.RuntimeClassNames.
	RuntimeClassNames map[string]string
	// SnapshotStorageConfig: see SandboxReconciler.SnapshotStorageConfig.
	SnapshotStorageConfig string
	client.Client
	Scheme *runtime.Scheme

	// Karmada reaches the Karmada control plane, the second fleet backend (Fleet v2 F4); nil when
	// the hub has none.
	Karmada *KarmadaConnection
	// MemberUsage stores what member clusters report of placed agents' usage; nil where the hub
	// runs no metering, which then keeps none.
	MemberUsage MemberUsageSink

	// SubReconcilers maps each facet name in reconcileOrder/teardownOrder to its
	// implementation. Populated by SetupWithManager (defaultSubReconcilers); tests swap
	// individual entries without changing this reconciler or its ordering.
	SubReconcilers map[string]subreconcilers.SubReconciler

	// Activity supplies the phase machine's Ready<->Idle<->Hibernated signal. Defaults
	// to NoopActivityProvider when nil.
	Activity ActivityProvider

	// Now is injectable for testing the phase machine's time-based transitions; nil
	// means time.Now.
	Now func() time.Time

	// TestModelBaseURLOverride, when non-empty, is threaded into the real kagent-backed
	// model/harness sub-reconcilers as their BaseURLOverride — the mechanism kind/CI e2e
	// uses to point every ExternalAPI ManagedAgent at mockllm without real provider keys.
	// Left empty in production, and superseded by LiteLLM below whenever that's
	// configured (kind/CI e2e sets both: LiteLLM routes real ManagedAgents, this override
	// remains what LiteLLM's own model_list points mockllm requests at).
	TestModelBaseURLOverride string

	// LiteLLM and LiteLLMBaseURL, when set, are threaded into KagentModelReconciler and
	// SandboxReconciler to route ExternalAPI ManagedAgents through the M7 provider router
	// instead of directly at a provider/BaseURLOverride — see those reconcilers' docs.
	LiteLLM        *litellm.Client
	LiteLLMBaseURL string
	// GuardianImage is threaded into SandboxReconciler for the M6 guardian sidecar it
	// injects. Empty uses intuticshim.Intutic.RenderSidecar's own default.
	GuardianImage string

	// GatewayName/GatewayNamespace are threaded into GatewayReconciler (M15). Empty
	// GatewayName disables that facet entirely (subreconcilers.NotRequested) — the chart
	// only sets these env vars when agentgateway.enabled.
	GatewayName      string
	GatewayNamespace string

	// InboundAuth are the issuers whose JWTs callers must present on every agent's A2A route,
	// threaded into GatewayReconciler (P7); empty leaves them open.
	InboundAuth []gateway.JWTProvider
	// SessionRouterAddr (host:port) is the gateway's session router (M5b), threaded into the
	// sandbox and gateway facets for sandbox.scope=session agents. Empty leaves those agents
	// reporting SessionScopeRequiresGateway / SessionRouterNotConfigured.
	SessionRouterAddr string

	// GatewayExtProcPodLabels are the labels the chart puts on the gateway ext-proc pods (the
	// session router runs there). With GatewayName they make up the two caller identities a
	// sandboxed harness's NetworkPolicy admits ingress from; see sandboxIngressPodSelectors.
	GatewayExtProcPodLabels map[string]string

	// SubstrateNamespace: see SubReconcilerOptions.SubstrateNamespace.
	SubstrateNamespace string

	// DecisionLogURL is usage-ingest's decision endpoint the guardians post to (Slice G);
	// empty when metering is off.
	DecisionLogURL string
	// GuardianDefaults are the chart's Presidio and nemo-shim endpoints (PRESIDIO_ANALYZER_URL,
	// PRESIDIO_ANONYMIZER_URL, NEMO_SHIM_URL) a GuardrailPolicy may leave implicit.
	GuardianDefaults intuticshim.Defaults

	// Kagent configures the kagent API the model/harness facets render against. The zero value
	// is kagent 1.0 in namespace "kagent".
	Kagent KagentOptions
	// MaxConcurrentReconciles overrides defaultMaxConcurrentReconciles (0 = use the
	// default). Found live during M12 load-test prep: the hardcoded value of 4 this field
	// replaces was a hard throughput ceiling independent of client-side QPS/Burst — at any
	// real multi-hundred-ManagedAgent scale, reconciles queue up behind this regardless of
	// how fast the API server itself can respond.
	MaxConcurrentReconciles int
}

// defaultMaxConcurrentReconciles is the concurrency this reconciler runs at when
// MaxConcurrentReconciles is left unset (0) — matches the value this repo shipped with
// before it became configurable.
const defaultMaxConcurrentReconciles = 4

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=managedagents,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=managedagents/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=managedagents/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *ManagedAgentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	ma := &platformv1beta1.ManagedAgent{}
	if err := r.Get(ctx, req.NamespacedName, ma); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !ma.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, ma)
	}

	if !controllerutil.ContainsFinalizer(ma, platformv1beta1.Finalizer) {
		controllerutil.AddFinalizer(ma, platformv1beta1.Finalizer)
		if err := r.Update(ctx, ma); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, err
		}
		// The Update above only changed .metadata; requeue rather than continuing with
		// what is now a stale copy of the object.
		return ctrl.Result{Requeue: true}, nil
	}

	if ma.Status.Phase == "" {
		ma.Status.Phase = platformv1beta1.PhasePending
	}

	// M22: the agent's AgentCard is a read-side artifact — failing to apply it is logged and
	// retried on the next pass, never allowed to affect the agent's own readiness.
	if err := r.ensureAgentCard(ctx, ma); err != nil {
		log.Error(err, "applying AgentCard")
	}

	// M23: a placed agent runs on fleet clusters, never here — see reconcilePlaced.
	if ma.Spec.Placement != nil {
		return r.reconcilePlaced(ctx, ma)
	}

	var errs []error
	for _, name := range reconcileOrder {
		sr := r.SubReconcilers[name]
		if sr == nil {
			continue
		}
		outcome, err := sr.Reconcile(ctx, ma)
		if err != nil {
			setCondition(&ma.Status.Conditions, ma.Generation, sr.ConditionType(), metav1.ConditionFalse, "ReconcileError", err.Error())
			errs = append(errs, err)
			log.Error(err, "sub-reconciler failed", "subReconciler", sr.Name())
			continue
		}
		setCondition(&ma.Status.Conditions, ma.Generation, sr.ConditionType(), outcome.Status, outcome.Reason, outcome.Message)
	}

	allReady := allSubConditionsReady(ma)
	anyFailed := anySubConditionFailed(ma)
	sandboxReason := conditionReason(ma.Status.Conditions, platformv1beta1.ConditionSandboxReady)
	hibernated := sandboxReason == reasonSandboxSuspended || sandboxReason == reasonSandboxResuming
	switch {
	case allReady:
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionReady, metav1.ConditionTrue, "AllSubReconcilersReady", "")
	case hibernated:
		// A suspended sandbox is the agent's own idle policy at work, not a failure.
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionReady, metav1.ConditionFalse, sandboxReason, "sandbox is hibernated; the next request resumes it")
	case anyFailed:
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionReady, metav1.ConditionFalse, "SubReconcilerFailed", "one or more sub-reconcilers reported an error")
	default:
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionReady, metav1.ConditionFalse, "Provisioning", "")
	}

	activity := r.activityProvider().Activity(ma)
	if hibernated {
		ma.Status.Phase = platformv1beta1.PhaseHibernated
	} else {
		ma.Status.Phase = computePhase(ma.Status.Phase, false, allReady, anyFailed, activity, sandboxTTLDeadline(ma), r.now())
	}
	ma.Status.ObservedGeneration = ma.Generation
	ma.Status.OperatorVersion = r.OperatorVersion

	if err := r.Status().Update(ctx, ma); err != nil {
		return ctrl.Result{}, err
	}

	if len(errs) > 0 {
		return ctrl.Result{}, kerrors.NewAggregate(errs)
	}

	return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
}

// ensureAgentCard server-side-applies ma's AgentCard (named after ma, spec.agentRef only)
// with ma as its controller owner: the API enforces one card per agent by name, and owner
// garbage collection removes the card with the agent. Status is AgentCardReconciler's.
func (r *ManagedAgentReconciler) ensureAgentCard(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	card := &platformv1beta1.AgentCard{
		// TypeMeta must be explicit for a typed SSA patch — see ToolBindingReconciler's
		// projected-Secret apply for the failure mode.
		TypeMeta:   metav1.TypeMeta{APIVersion: platformv1beta1.GroupVersion.String(), Kind: "AgentCard"},
		ObjectMeta: metav1.ObjectMeta{Name: ma.Name, Namespace: ma.Namespace},
		Spec:       platformv1beta1.AgentCardSpec{AgentRef: ma.Name},
	}
	return NewApplier(r.Client, r.Scheme).Apply(ctx, card, ma)
}

// reconcileDelete runs teardownOrder against ma's sub-reconcilers and removes the
// finalizer once every one reports done (nil error). Idempotent: a sub-reconciler's
// Teardown must tolerate being called repeatedly across requeues.
func (r *ManagedAgentReconciler) reconcileDelete(ctx context.Context, ma *platformv1beta1.ManagedAgent) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(ma, platformv1beta1.Finalizer) {
		return ctrl.Result{}, nil
	}
	if ma.Spec.Placement != nil {
		return r.reconcileDeletePlaced(ctx, ma)
	}

	for _, name := range teardownOrder {
		sr := r.SubReconcilers[name]
		if sr == nil {
			continue
		}
		// A kind this cluster doesn't serve (an optional upstream such as kagent or
		// agent-sandbox isn't installed) cannot have instances to clean up, so its facet's
		// teardown is complete. Without this a ManagedAgent can never be deleted on such a
		// cluster — found live on an M23 fleet spoke, where a withdrawn agent then wedged its
		// ManifestWork and, through it, the hub agent's own deletion.
		if err := sr.Teardown(ctx, ma); err != nil && !meta.IsNoMatchError(err) {
			return ctrl.Result{}, err
		}
	}

	controllerutil.RemoveFinalizer(ma, platformv1beta1.Finalizer)
	if err := r.Update(ctx, ma); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *ManagedAgentReconciler) activityProvider() ActivityProvider {
	if r.Activity != nil {
		return r.Activity
	}
	return NoopActivityProvider{}
}

func (r *ManagedAgentReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// sandboxTTLDeadline returns the sandbox's shutdown deadline, when known. SandboxReconciler
// mirrors the bound SandboxClaim's lifecycle.shutdownTime into ma.Status.SandboxTTLDeadline
// on every successful pass; nil when sandboxing is disabled or not yet ready.
func sandboxTTLDeadline(ma *platformv1beta1.ManagedAgent) *metav1.Time {
	return ma.Status.SandboxTTLDeadline
}

// defaultSubReconcilers returns the production sub-reconciler set, keyed to match
// reconcileOrder/teardownOrder. Model and harness are the real kagent-backed
// implementations landed in M4; sandbox and network are the real agent-sandbox-backed
// implementations landed in M5 (sandbox gained M6's guardian injection and M7's LiteLLM
// wiring); guardrail is the real M6 status reconciler; telemetry is the real M16 reconciler
// (see TelemetryReconciler's doc), replacing the M2 stub. SetupWithManager uses this by
// default; tests may substitute their own map.
// KagentOptions is everything the kagent adapter needs beyond a ManagedAgent: which kagent
// API to render (item 3 of docs/roadmap/trigger-gated-evaluation.md), where kagent lives, and
// — for v1alpha3 only — the platform-level Harness inputs a ManagedAgent cannot supply.
type KagentOptions struct {
	// API is the kagent API rendered against (kagent 1.0, v1alpha3); see kagent.API.
	API kagent.API
	// Namespace is where kagent-controller runs. Empty means kagent.DefaultNamespace. Before
	// this struct existed KagentHarnessReconciler.KagentNamespace was declared but never set.
	Namespace string
	// WorkerPool names the Substrate WorkerPool every v1alpha3 Harness runs its actors in
	// (resolved in the agent's namespace by kagent). Empty means "kagent-default".
	WorkerPool string
	// SnapshotLocation is Harness.spec.substrate.snapshotPolicy.location (v1alpha3, required).
	SnapshotLocation string
	// ADKImage is kagent's digest-pinned golang-adk image every v1alpha3 Harness runs
	// (Harness.spec.workload.image; v1alpha3, required for Declarative agents).
	ADKImage string
	// GRPCEndpoint is the kagent controller's gRPC address the Session broker and the
	// session router's A2A bridge dial (v1alpha3). Empty derives it from Namespace.
	GRPCEndpoint string
	// Principal is the x-user-id the platform presents to kagent when creating and invoking
	// instances (v1alpha3). Instances are creator-scoped, so the broker and the router must
	// agree; empty means instance.DefaultPrincipal.
	Principal string
}

// defaultKagentWorkerPool matches kagent's own chart default (substrateWorkerPool name).
const defaultKagentWorkerPool = "kagent-default"

// workerPool is the Substrate WorkerPool name every agent namespace must carry (kagent resolves
// a Harness's workerPoolRef in the AgentTemplate's own namespace).
func (o KagentOptions) workerPool() string {
	if o.WorkerPool != "" {
		return o.WorkerPool
	}
	return defaultKagentWorkerPool
}

// workerPoolFor is the WorkerPool an agent of class runs in: the namespace's default pool, or for
// a Substrate SandboxClass the class's own pool beside it (the Workspace reconciler creates both).
func (o KagentOptions) workerPoolFor(class *platformv1beta1.SandboxClass) string {
	if class == nil || class.Spec.Provider != platformv1beta1.SandboxProviderSubstrate {
		return o.workerPool()
	}
	return substrate.ClassPoolName(o.workerPool(), class.Name)
}

// snapshotLocationFor is where actors of class (nil: none) keep their snapshots: the class's own
// location, else the operator's default.
func (o KagentOptions) snapshotLocationFor(class *platformv1beta1.SandboxClass) string {
	if class != nil && class.Spec.Substrate != nil && class.Spec.Substrate.SnapshotLocation != "" {
		return class.Spec.Substrate.SnapshotLocation
	}
	return o.SnapshotLocation
}

func (o KagentOptions) namespace() string {
	if o.Namespace != "" {
		return o.Namespace
	}
	return kagent.DefaultNamespace
}

// GRPCTarget is the dialable kagent controller address for v1alpha3 instance brokering.
func (o KagentOptions) GRPCTarget() string {
	if o.GRPCEndpoint != "" {
		return o.GRPCEndpoint
	}
	return kagent.ControllerGRPCEndpoint(o.namespace())
}

func (o KagentOptions) harnessInputs() kagent.HarnessInputs {
	return kagent.HarnessInputs{WorkloadImage: o.ADKImage, WorkerPool: o.workerPool(), SnapshotLocation: o.SnapshotLocation}
}

// SubReconcilerOptions is the configuration defaultSubReconcilers threads into the facets —
// a struct rather than the positional list it replaced (eight parameters and growing), so a
// new facet knob is one field, not a signature change at every call site.
type SubReconcilerOptions struct {
	// RuntimeClassNames maps a ManagedAgent sandbox.runtime value to the RuntimeClass the
	// cluster provides under a different name (SANDBOX_RUNTIME_CLASS_NAMES); unmapped values
	// name their RuntimeClass directly.
	RuntimeClassNames map[string]string
	// SnapshotStorageConfig: see SandboxReconciler.SnapshotStorageConfig.
	SnapshotStorageConfig string
	BaseURLOverride       string
	// Activity anchors a suspending sandbox's idle deadline (SandboxReconciler.Activity).
	Activity       ActivityProvider
	LiteLLM        *litellm.Client
	LiteLLMBaseURL string
	GuardianImage  string
	// GuardianDefaults: see ManagedAgentReconciler.GuardianDefaults.
	GuardianDefaults intuticshim.Defaults
	// DecisionLogURL: see ManagedAgentReconciler.DecisionLogURL.
	DecisionLogURL   string
	GatewayName      string
	GatewayNamespace string
	// SessionRouterAddr is host:port; see ManagedAgentReconciler.SessionRouterAddr.
	SessionRouterAddr string
	// InboundAuth: see ManagedAgentReconciler.InboundAuth.
	InboundAuth []gateway.JWTProvider
	// GatewayExtProcPodLabels: see ManagedAgentReconciler.GatewayExtProcPodLabels.
	GatewayExtProcPodLabels map[string]string
	// SubstrateNamespace is where Agent Substrate runs (its egress gateway is the source of
	// every actor's model call); empty means the platform default.
	SubstrateNamespace string
	Kagent             KagentOptions
}

// sandboxIngressPodSelectors names the pods in the gateway namespace that invoke a sandboxed
// harness — the gateway proxy (by agentgateway's deployer label) and the ext-proc pod the
// session router runs in — for pkg/sandbox.BuildNetworkPolicy. Nil when no gateway is
// configured, which admits the whole system namespace instead.
func (o SubReconcilerOptions) sandboxIngressPodSelectors() []map[string]string {
	var selectors []map[string]string
	if o.GatewayName != "" {
		selectors = append(selectors, map[string]string{gateway.PodLabelGatewayName: o.GatewayName})
	}
	if len(o.GatewayExtProcPodLabels) > 0 {
		selectors = append(selectors, o.GatewayExtProcPodLabels)
	}
	return selectors
}

// sessionRouterHostPort splits addr into the host and port the gateway facet needs for an
// AgentgatewayBackend; a missing or unparsable port falls back to harness.Port, which is what
// the router listens on by convention (see cmd/gateway-extproc).
func sessionRouterHostPort(addr string) (string, int32) {
	if addr == "" {
		return "", 0
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr, harness.Port
	}
	n, err := strconv.Atoi(port)
	if err != nil || n <= 0 || n > 65535 {
		return host, harness.Port
	}
	return host, int32(n)
}

func defaultSubReconcilers(c client.Client, scheme *runtime.Scheme, o SubReconcilerOptions) map[string]subreconcilers.SubReconciler {
	applier := NewApplier(c, scheme)
	routerHost, routerPort := sessionRouterHostPort(o.SessionRouterAddr)
	return map[string]subreconcilers.SubReconciler{
		facetModel: &KagentModelReconciler{
			Client: c, Applier: applier, BaseURLOverride: o.BaseURLOverride,
			LiteLLM: o.LiteLLM, LiteLLMBaseURL: o.LiteLLMBaseURL, KagentAPI: o.Kagent.API,
			GatewayName: o.GatewayName, GatewayNamespace: o.GatewayNamespace,
		},
		facetHarness: &KagentHarnessReconciler{
			Client: c, Applier: applier, BaseURLOverride: o.BaseURLOverride,
			GatewayName: o.GatewayName, GatewayNamespace: o.GatewayNamespace, Kagent: o.Kagent},
		facetSandbox: &SandboxReconciler{
			Client: c, Applier: applier, BaseURLOverride: o.BaseURLOverride,
			LiteLLM: o.LiteLLM, LiteLLMBaseURL: o.LiteLLMBaseURL, GuardianImage: o.GuardianImage, GuardianDefaults: o.GuardianDefaults, DecisionLogURL: o.DecisionLogURL,
			GatewayName: o.GatewayName, GatewayNamespace: o.GatewayNamespace,
			SessionRouterAddr: o.SessionRouterAddr, KagentNamespace: o.Kagent.namespace(), KagentAPI: o.Kagent.API,
			SystemIngressPodSelectors: o.sandboxIngressPodSelectors(), Activity: o.Activity,
			RuntimeClassNames: o.RuntimeClassNames, SnapshotStorageConfig: o.SnapshotStorageConfig,
		},
		facetGuardrail: &GuardrailReconciler{Client: c, Applier: applier,
			LiteLLM: o.LiteLLM, LiteLLMBaseURL: o.LiteLLMBaseURL, GuardianImage: o.GuardianImage, Defaults: o.GuardianDefaults, DecisionLogURL: o.DecisionLogURL,
			SubstrateNamespace: o.SubstrateNamespace, KagentNamespace: o.Kagent.namespace(),
			GatewayName: o.GatewayName, GatewayNamespace: o.GatewayNamespace},
		facetGateway: &GatewayReconciler{
			Client: c, Applier: applier, GatewayName: o.GatewayName, GatewayNamespace: o.GatewayNamespace,
			SessionRouterHost: routerHost, SessionRouterPort: routerPort, Kagent: o.Kagent, InboundAuth: o.InboundAuth,
		},
		facetNetwork:   &NetworkReconciler{Client: c, Kagent: o.Kagent},
		facetTelemetry: &TelemetryReconciler{Client: c},
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *ManagedAgentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.SubReconcilers == nil {
		r.SubReconcilers = defaultSubReconcilers(mgr.GetClient(), mgr.GetScheme(), SubReconcilerOptions{
			BaseURLOverride: r.TestModelBaseURLOverride, LiteLLM: r.LiteLLM, LiteLLMBaseURL: r.LiteLLMBaseURL,
			GuardianImage: r.GuardianImage, GuardianDefaults: r.GuardianDefaults, DecisionLogURL: r.DecisionLogURL,
			GatewayName: r.GatewayName, GatewayNamespace: r.GatewayNamespace,
			SessionRouterAddr: r.SessionRouterAddr, InboundAuth: r.InboundAuth, GatewayExtProcPodLabels: r.GatewayExtProcPodLabels,
			SubstrateNamespace: r.SubstrateNamespace, Kagent: r.Kagent, Activity: r.Activity,
			RuntimeClassNames: r.RuntimeClassNames, SnapshotStorageConfig: r.SnapshotStorageConfig,
		})
	}
	maxConcurrent := r.MaxConcurrentReconciles
	if maxConcurrent == 0 {
		maxConcurrent = defaultMaxConcurrentReconciles
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.ManagedAgent{}).
		Named("managedagent").
		// A self-hosted agent waits on its ModelPool (Serving, then registered in the router);
		// the pool's status change is what should re-run it, not the 30 s heartbeat.
		Watches(&platformv1beta1.ModelPool{}, handler.EnqueueRequestsFromMapFunc(agentsPinnedToPool(mgr.GetClient()))).
		// A HarnessClass supplies its agents' image and container defaults: a new image rolls
		// their sandboxes, and a class created after its agents is what gets them running.
		Watches(&platformv1beta1.HarnessClass{}, handler.EnqueueRequestsFromMapFunc(agentsOfHarnessClass(mgr.GetClient()))).
		// A SandboxClass becoming Ready (or not) is what lets its agents run, or stops them.
		Watches(&platformv1beta1.SandboxClass{}, handler.EnqueueRequestsFromMapFunc(agentsOfSandboxClass(mgr.GetClient()))).
		// A ToolBinding becoming Bound (or changing its tool) is what puts the tool into the
		// agent's harness env and tool list; the binding names its agent.
		Watches(&platformv1beta1.ToolBinding{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			tb, ok := obj.(*platformv1beta1.ToolBinding)
			if !ok || tb.Spec.AgentRef == "" {
				return nil
			}
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: tb.Namespace, Name: tb.Spec.AgentRef}}}
		})).
		WithOptions(ctrlcontroller.Options{
			MaxConcurrentReconciles: maxConcurrent,
			// 1s base, 5m cap: the implementation plan's exponential-backoff curve for
			// reconcile errors. Success paths use the fixed 30s drift-resync
			// RequeueAfter set in Reconcile, not this rate limiter.
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Second, 5*time.Minute),
		}).
		Complete(r)
}

// agentsOfSandboxClass maps a SandboxClass event to every ManagedAgent naming it
// (IndexManagedAgentBySandboxClass).
func agentsOfSandboxClass(c client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		list := &platformv1beta1.ManagedAgentList{}
		if err := c.List(ctx, list, client.MatchingFields{IndexManagedAgentBySandboxClass: obj.GetName()}); err != nil {
			logf.FromContext(ctx).Error(err, "Could not list ManagedAgents of SandboxClass", "class", obj.GetName())
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(list.Items))
		for i := range list.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
		return reqs
	}
}

// agentSandboxClass resolves the SandboxClass ma names for a facet: nil when it names none, and an
// outcome when ma cannot run in it here (missing, the wrong provider for ma, not Ready, or sharing
// the host kernel with a tenant that requires isolation). Every facet whose work depends on the
// class reports the same outcome, so the agent's conditions agree. This is the check fleet spokes
// rely on: they run without admission webhooks.
func agentSandboxClass(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) (*platformv1beta1.SandboxClass, *subreconcilers.Outcome, error) {
	class, problem, err := sandboxclass.Resolve(ctx, c, ma)
	if class != nil && ma.Spec.TenantRef != "" {
		tenant := &platformv1beta1.Tenant{}
		switch terr := c.Get(ctx, client.ObjectKey{Name: ma.Spec.TenantRef}, tenant); {
		case terr == nil:
			problem = sandboxclass.PermitsTenant(class, tenant)
		case !apierrors.IsNotFound(terr):
			return nil, nil, fmt.Errorf("reading Tenant %s: %w", ma.Spec.TenantRef, terr)
		}
	}
	if problem != nil {
		return nil, &subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: problem.Reason, Message: problem.Message}, nil
	}
	return class, nil, err
}

// ptrOutcome is o, or the zero outcome when o is nil (an error path, where the caller ignores it).
func ptrOutcome(o *subreconcilers.Outcome) subreconcilers.Outcome {
	if o == nil {
		return subreconcilers.Outcome{}
	}
	return *o
}

// agentsOfHarnessClass maps a HarnessClass event to every ManagedAgent, in any namespace, whose
// spec.harness.type names it (IndexManagedAgentByHarnessClass).
func agentsOfHarnessClass(c client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		list := &platformv1beta1.ManagedAgentList{}
		if err := c.List(ctx, list, client.MatchingFields{IndexManagedAgentByHarnessClass: obj.GetName()}); err != nil {
			logf.FromContext(ctx).Error(err, "Could not list ManagedAgents of HarnessClass", "class", obj.GetName())
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(list.Items))
		for i := range list.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
		return reqs
	}
}

// agentsPinnedToPool maps a ModelPool event to the ManagedAgents in its namespace whose
// spec.model.modelPoolRef names it (IndexManagedAgentByModelPool).
func agentsPinnedToPool(c client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		list := &platformv1beta1.ManagedAgentList{}
		if err := c.List(ctx, list, client.InNamespace(obj.GetNamespace()),
			client.MatchingFields{IndexManagedAgentByModelPool: obj.GetName()}); err != nil {
			logf.FromContext(ctx).Error(err, "Could not list ManagedAgents pinned to ModelPool", "pool", obj.GetName())
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(list.Items))
		for i := range list.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
		return reqs
	}
}
