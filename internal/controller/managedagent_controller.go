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
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/internal/controller/subreconcilers"
	"github.com/ishangupta-ds/agent-idp/pkg/litellm"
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
	facetNetwork   = "network"
	facetTelemetry = "telemetry"
)

// reconcileOrder is the forward fan-out order (LLD §2's pseudocode): model and harness
// first (the workload itself), then sandbox (needs the harness image), then guardrail and
// network (the protective layers, which need to know what they're protecting).
var reconcileOrder = []string{facetModel, facetHarness, facetSandbox, facetGuardrail, facetNetwork, facetTelemetry}

// teardownOrder is deliberately NOT the reverse of reconcileOrder: the protective layers
// (guardrail, network) are removed LAST during deletion, so the workload is never briefly
// unprotected mid-teardown. Telemetry has no owned resources to tear down but is included
// for symmetry/completeness with future implementations.
var teardownOrder = []string{facetGuardrail, facetNetwork, facetSandbox, facetHarness, facetModel, facetTelemetry}

// ManagedAgentReconciler reconciles a ManagedAgent object
type ManagedAgentReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// SubReconcilers maps each facet name in reconcileOrder/teardownOrder to its
	// implementation. Populated by SetupWithManager with the M2 stubs
	// (subreconcilers.ModelStub, etc.); later milestones swap individual entries for
	// real implementations without changing this reconciler or its ordering.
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

	ma := &platformv1alpha1.ManagedAgent{}
	if err := r.Get(ctx, req.NamespacedName, ma); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !ma.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, ma)
	}

	if !controllerutil.ContainsFinalizer(ma, platformv1alpha1.Finalizer) {
		controllerutil.AddFinalizer(ma, platformv1alpha1.Finalizer)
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
		ma.Status.Phase = platformv1alpha1.PhasePending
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

	allReady := allSubConditionsReady(ma.Status.Conditions)
	anyFailed := anySubConditionFailed(ma.Status.Conditions)
	switch {
	case allReady:
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1alpha1.ConditionReady, metav1.ConditionTrue, "AllSubReconcilersReady", "")
	case anyFailed:
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1alpha1.ConditionReady, metav1.ConditionFalse, "SubReconcilerFailed", "one or more sub-reconcilers reported an error")
	default:
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1alpha1.ConditionReady, metav1.ConditionFalse, "Provisioning", "")
	}

	activity := r.activityProvider().Activity(ma)
	ma.Status.Phase = computePhase(ma.Status.Phase, false, allReady, anyFailed, activity, sandboxTTLDeadline(ma), r.now())
	ma.Status.ObservedGeneration = ma.Generation

	if err := r.Status().Update(ctx, ma); err != nil {
		return ctrl.Result{}, err
	}

	if len(errs) > 0 {
		return ctrl.Result{}, kerrors.NewAggregate(errs)
	}

	return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
}

// reconcileDelete runs teardownOrder against ma's sub-reconcilers and removes the
// finalizer once every one reports done (nil error). Idempotent: a sub-reconciler's
// Teardown must tolerate being called repeatedly across requeues.
func (r *ManagedAgentReconciler) reconcileDelete(ctx context.Context, ma *platformv1alpha1.ManagedAgent) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(ma, platformv1alpha1.Finalizer) {
		return ctrl.Result{}, nil
	}

	for _, name := range teardownOrder {
		sr := r.SubReconcilers[name]
		if sr == nil {
			continue
		}
		if err := sr.Teardown(ctx, ma); err != nil {
			return ctrl.Result{}, err
		}
	}

	controllerutil.RemoveFinalizer(ma, platformv1alpha1.Finalizer)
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
func sandboxTTLDeadline(ma *platformv1alpha1.ManagedAgent) *metav1.Time {
	return ma.Status.SandboxTTLDeadline
}

// defaultSubReconcilers returns the production sub-reconciler set, keyed to match
// reconcileOrder/teardownOrder. Model and harness are the real kagent-backed
// implementations landed in M4; sandbox and network are the real agent-sandbox-backed
// implementations landed in M5 (sandbox gained M6's guardian injection and M7's LiteLLM
// wiring); guardrail is the real M6 status reconciler; telemetry remains the M2 stub until
// M9 replaces it. SetupWithManager uses this by default; tests may substitute their own map.
func defaultSubReconcilers(
	c client.Client, scheme *runtime.Scheme, baseURLOverride string,
	liteLLM *litellm.Client, liteLLMBaseURL, guardianImage string,
) map[string]subreconcilers.SubReconciler {
	applier := NewApplier(c, scheme)
	return map[string]subreconcilers.SubReconciler{
		facetModel: &KagentModelReconciler{
			Client: c, Applier: applier, BaseURLOverride: baseURLOverride,
			LiteLLM: liteLLM, LiteLLMBaseURL: liteLLMBaseURL,
		},
		facetHarness: &KagentHarnessReconciler{
			Client: c, Applier: applier, BaseURLOverride: baseURLOverride,
		},
		facetSandbox: &SandboxReconciler{
			Client: c, Applier: applier, BaseURLOverride: baseURLOverride,
			LiteLLM: liteLLM, LiteLLMBaseURL: liteLLMBaseURL, GuardianImage: guardianImage,
		},
		facetGuardrail: &GuardrailReconciler{Client: c},
		facetNetwork:   NetworkReconciler{},
		facetTelemetry: subreconcilers.TelemetryStub{},
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *ManagedAgentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.SubReconcilers == nil {
		r.SubReconcilers = defaultSubReconcilers(
			mgr.GetClient(), mgr.GetScheme(), r.TestModelBaseURLOverride, r.LiteLLM, r.LiteLLMBaseURL, r.GuardianImage)
	}
	maxConcurrent := r.MaxConcurrentReconciles
	if maxConcurrent == 0 {
		maxConcurrent = defaultMaxConcurrentReconciles
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.ManagedAgent{}).
		Named("managedagent").
		WithOptions(ctrlcontroller.Options{
			MaxConcurrentReconciles: maxConcurrent,
			// 1s base, 5m cap: the implementation plan's exponential-backoff curve for
			// reconcile errors. Success paths use the fixed 30s drift-resync
			// RequeueAfter set in Reconcile, not this rate limiter.
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Second, 5*time.Minute),
		}).
		Complete(r)
}
