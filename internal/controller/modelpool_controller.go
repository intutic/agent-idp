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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/sglangstandalone"
	"github.com/intutic/agent-idp/pkg/backends/vllmstandalone"
	"github.com/intutic/agent-idp/pkg/ray"
)

// servingModeStandalone is ModelPoolServing.Mode's non-default enum value (the CRD default
// and every other valid value, per its own kubebuilder Enum marker, is RayService — the
// production path Reconcile falls through to).
const servingModeStandalone = "Standalone"

// modelPoolRequeueInterval is how often an in-flight (not-yet-Ready) backend is re-polled.
// This reconciler has no watch on the RayService/Deployment it owns (see reconcileRayService/
// reconcileStandalone's doc for the real bug found live that this fixes), so re-checking
// status is entirely this poll loop's job — 15s, not modelArtifactRequeueInterval's 5s: a
// real model download+load routinely takes minutes, so polling that fast just adds load
// without changing how quickly the pool actually goes Ready.
const modelPoolRequeueInterval = 15 * time.Second

// defaultRayVersion/defaultRayServeImage/defaultVLLMStandaloneImage are used when the
// corresponding ModelPoolReconciler field is empty — the same optional-override-with-
// sane-default pattern as SandboxReconciler.GuardianImage.
const (
	defaultRayVersion    = "2.56.0"
	defaultRayServeImage = "rayproject/ray:2.56.0"
	// MUST stay a multi-arch tag. vLLM publishes latest-arm64 / latest-x86_64 alongside the
	// multi-arch latest and vX.Y.Z, and this default was pinned to the arm64-only tag —
	// convenient on an Apple Silicon laptop, unpullable on every amd64 cluster, which is
	// essentially every real one. It went unseen because M8's vLLM spec only ever ran on that
	// laptop. Check `docker manifest inspect` lists amd64 before changing this.
	//
	// v0.29.0's amd64 half was verified live on a GKE e2-standard-4 node (2026-09-20): this
	// exact Deployment shape reached Ready in 9m11s and returned real generated tokens
	// ("Hello! How can I help you today?", 10 completion tokens, fingerprint
	// vllm-0.29.0-f3ed6017). Note the first request is what triggers vLLM's CPU compilation,
	// so it blocks for minutes AFTER /health already reports 200 — a 180s client timeout was
	// not enough on 2 vCPUs, which matters for anything that probes this path.
	defaultVLLMStandaloneImage = "vllm/vllm-openai-cpu:v0.29.0"
	// The CUDA build (multi-arch; the arm64 half is CUDA for Grace, not a CPU build). SGLang
	// publishes its CPU engine as the separate, amd64-only -xeon tag — dev-values.yaml points
	// SGLANG_STANDALONE_IMAGE there for CPU clusters. Verified live on GKE g2-standard-4 + L4
	// (M8b lane, docs/lanes/live-gke-lanes.md); the kind lane on Apple silicon cannot run
	// either SGLang image, which is why M8's SGLang spec skips there.
	defaultSGLangStandaloneImage = "lmsysorg/sglang:v0.5.20"
)

// ModelPoolReconciler reconciles a ModelPool object: gates on its referenced
// ModelArtifact being Verified and LicenseApproved, then builds either a RayService
// (production; pkg/ray) or a Standalone Deployment+Service running the pool's engine —
// vLLM (pkg/backends/vllmstandalone; the CPU-testable, real-token path on kind) or SGLang
// (pkg/backends/sglangstandalone) — per spec.serving.mode/engine, surfacing ArtifactReady
// and Serving.
type ModelPoolReconciler struct {
	client.Client
	Scheme  *runtime.Scheme
	Applier *Applier

	// RayServeImage/RayVersion/VLLMStandaloneImage/SGLangStandaloneImage override the
	// built-in defaults. Empty uses the matching default* constant above.
	RayServeImage         string
	RayVersion            string
	VLLMStandaloneImage   string
	SGLangStandaloneImage string

	// VolcanoQueue names the Volcano Queue every RayService this reconciler builds gets
	// gang-scheduled through (M12e). Empty when Volcano isn't enabled — see
	// ray.Options.VolcanoQueue's doc.
	VolcanoQueue string
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelpools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelpools/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelpools/finalizers,verbs=update
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelartifacts,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=managedagents,verbs=list
// +kubebuilder:rbac:groups=ray.io,resources=rayservices,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete

func (r *ModelPoolReconciler) rayServeImage() string {
	if r.RayServeImage != "" {
		return r.RayServeImage
	}
	return defaultRayServeImage
}

func (r *ModelPoolReconciler) rayVersion() string {
	if r.RayVersion != "" {
		return r.RayVersion
	}
	return defaultRayVersion
}

func (r *ModelPoolReconciler) vllmStandaloneImage() string {
	if r.VLLMStandaloneImage != "" {
		return r.VLLMStandaloneImage
	}
	return defaultVLLMStandaloneImage
}

func (r *ModelPoolReconciler) sglangStandaloneImage() string {
	if r.SGLangStandaloneImage != "" {
		return r.SGLangStandaloneImage
	}
	return defaultSGLangStandaloneImage
}

// Reconcile drives pool toward Serving via the mode-selected backend.
func (r *ModelPoolReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	pool := &platformv1beta1.ModelPool{}
	if err := r.Get(ctx, req.NamespacedName, pool); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !pool.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, pool)
	}

	if !controllerutil.ContainsFinalizer(pool, platformv1beta1.Finalizer) {
		controllerutil.AddFinalizer(pool, platformv1beta1.Finalizer)
		if err := r.Update(ctx, pool); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	modelSource, ready, err := r.checkArtifact(ctx, pool)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ready {
		if err := r.Status().Update(ctx, pool); err != nil {
			return ctrl.Result{}, err
		}
		// Same no-watch gap as reconcileRayService/reconcileStandalone: nothing
		// re-triggers this ModelPool's Reconcile when the referenced ModelArtifact later
		// becomes Verified, so this must poll rather than wait.
		return ctrl.Result{RequeueAfter: modelPoolRequeueInterval}, nil
	}

	if pool.Spec.Serving.Mode == servingModeStandalone {
		return r.reconcileStandalone(ctx, pool, modelSource)
	}
	return r.reconcileRayService(ctx, pool, modelSource)
}

// checkArtifact resolves pool's referenced ModelArtifact and reports ArtifactReady.
// Returns the model source to serve (see BuildDeployment's doc for why this is the
// artifact's spec.source.ref, not its status.uri, until M10a's onboarding stub is
// replaced) and whether the pool may proceed to build its serving backend.
func (r *ModelPoolReconciler) checkArtifact(
	ctx context.Context, pool *platformv1beta1.ModelPool,
) (modelSource string, ready bool, err error) {
	artifact := &platformv1beta1.ModelArtifact{}
	getErr := r.Get(ctx, client.ObjectKey{Namespace: pool.Namespace, Name: pool.Spec.ArtifactRef}, artifact)
	switch {
	case apierrors.IsNotFound(getErr):
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionArtifactReady,
			metav1.ConditionFalse, "ArtifactNotFound", "ModelArtifact "+pool.Spec.ArtifactRef+" not found")
		return "", false, nil
	case getErr != nil:
		return "", false, getErr
	}

	verified := conditionTrue(artifact.Status.Conditions, platformv1beta1.ConditionVerified)
	licenseApproved := conditionTrue(artifact.Status.Conditions, platformv1beta1.ConditionLicenseApproved)
	if !verified || !licenseApproved {
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionArtifactReady,
			metav1.ConditionFalse, "ArtifactNotVerified",
			fmt.Sprintf("ModelArtifact %s: verified=%v licenseApproved=%v", pool.Spec.ArtifactRef, verified, licenseApproved))
		return "", false, nil
	}

	setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionArtifactReady,
		metav1.ConditionTrue, "ArtifactVerified", "")
	return artifact.Spec.Source.Ref, true, nil
}

// reconcileStandalone applies the engine's Deployment+Service (spec.serving.engine, M8b: vllm
// or sglang — two builders with one shape, so this function never learns engine flags) and
// polls the Deployment for readiness.
func (r *ModelPoolReconciler) reconcileStandalone(
	ctx context.Context, pool *platformv1beta1.ModelPool, modelSource string,
) (ctrl.Result, error) {
	var (
		dep      *appsv1.Deployment
		svc      *corev1.Service
		endpoint string
	)
	switch pool.Spec.Serving.Engine {
	case platformv1beta1.ServingEngineSGLang:
		dep = sglangstandalone.BuildDeployment(pool, r.sglangStandaloneImage(), modelSource)
		svc = sglangstandalone.BuildService(pool)
		endpoint = sglangstandalone.Endpoint(pool)
	default: // "" (pre-M8b objects) and vllm
		dep = vllmstandalone.BuildDeployment(pool, r.vllmStandaloneImage(), modelSource)
		svc = vllmstandalone.BuildService(pool)
		endpoint = vllmstandalone.Endpoint(pool)
	}
	if err := r.Applier.Apply(ctx, dep, pool); err != nil {
		return ctrl.Result{}, fmt.Errorf("applying Standalone Deployment: %w", err)
	}
	if err := r.Applier.Apply(ctx, svc, pool); err != nil {
		return ctrl.Result{}, fmt.Errorf("applying Standalone Service: %w", err)
	}

	live := &appsv1.Deployment{}
	getErr := r.Get(ctx, client.ObjectKey{Namespace: dep.Namespace, Name: dep.Name}, live)
	found := true
	if apierrors.IsNotFound(getErr) {
		found = false
	} else if getErr != nil {
		return ctrl.Result{}, getErr
	}

	pool.Status.ServingEndpoint = endpoint
	if !found || live.Status.ReadyReplicas == 0 {
		pool.Status.Replicas = 0
		pool.Status.HeadReady = false
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing,
			metav1.ConditionFalse, "DeploymentNotReady", "")
		if err := r.Status().Update(ctx, pool); err != nil {
			return ctrl.Result{}, err
		}
		// Poll, don't wait for the next spec/metadata change: this reconciler has no
		// watch on the Deployment it owns (verified live, Aug 2026 — without this, a real
		// vLLM pod's multi-minute model download+JIT-compile finished long before the
		// ModelPool's own status ever caught up, since nothing ever re-triggered
		// Reconcile). Same self-polling pattern as ModelArtifactReconciler.
		return ctrl.Result{RequeueAfter: modelPoolRequeueInterval}, nil
	}

	pool.Status.Replicas = live.Status.ReadyReplicas
	pool.Status.HeadReady = true // Standalone has no separate head; the single Deployment IS the pool.
	setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing,
		metav1.ConditionTrue, "DeploymentReady", "")
	return ctrl.Result{}, r.Status().Update(ctx, pool)
}

func (r *ModelPoolReconciler) reconcileRayService(
	ctx context.Context, pool *platformv1beta1.ModelPool, modelSource string,
) (ctrl.Result, error) {
	loraPrefix := ""
	if len(pool.Spec.Adapters) > 0 {
		loraPrefix = fmt.Sprintf("s3://models/loras/%s/%s/", pool.Namespace, pool.Name)
	}

	rs, err := ray.BuildRayService(pool, modelSource, loraPrefix, ray.Options{
		Image: r.rayServeImage(), RayVersion: r.rayVersion(), VolcanoQueue: r.VolcanoQueue,
	})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("building RayService: %w", err)
	}
	if err := r.Applier.Apply(ctx, rs, pool); err != nil {
		return ctrl.Result{}, fmt.Errorf("applying RayService: %w", err)
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(ray.RayServiceGVK)
	if err := r.Get(ctx, client.ObjectKey{Namespace: rs.GetNamespace(), Name: rs.GetName()}, live); err != nil {
		return ctrl.Result{}, fmt.Errorf("getting RayService: %w", err)
	}

	pool.Status.ServingEndpoint = fmt.Sprintf("http://%s-serve-svc.%s.svc.cluster.local:8000/v1", pool.Name, pool.Namespace)
	// KubeRay v1.6.2's RayService reports readiness via a standard status.conditions[]
	// entry (type "Ready") — verified live against a real install; there is no
	// status.serviceStatus string field (that was this reconciler's original, wrong
	// assumption, caught only by inspecting a real RayService object's status).
	rsConditions, found, _ := unstructured.NestedSlice(live.Object, "status", "conditions")
	ready, readyMessage := rayServiceReadyCondition(rsConditions)
	switch {
	case ready == metav1.ConditionTrue:
		pool.Status.HeadReady = true
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing,
			metav1.ConditionTrue, "RayServiceRunning", "")
		return ctrl.Result{}, r.Status().Update(ctx, pool)
	case !found || ready == "":
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing,
			metav1.ConditionUnknown, "RayServiceStatusUnknown", "KubeRay has not reported a Ready condition yet")
	default:
		pool.Status.HeadReady = false
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing,
			metav1.ConditionFalse, "RayServiceNotRunning", readyMessage)
	}

	if err := r.Status().Update(ctx, pool); err != nil {
		return ctrl.Result{}, err
	}
	// Poll, don't wait for the next spec/metadata change: this reconciler has no watch on
	// the RayService it owns (verified live, Aug 2026 — a real RayCluster starting up and
	// KubeRay updating status.conditions never on its own re-triggered this ModelPool's
	// Reconcile, so status stayed stuck at Unknown well past when KubeRay had already
	// moved it to False). Same self-polling pattern as ModelArtifactReconciler.
	return ctrl.Result{RequeueAfter: modelPoolRequeueInterval}, nil
}

// conditionKeyType/conditionKeyStatus/conditionKeyMessage are the map keys a
// metav1.Condition-shaped []any entry uses once read back off an unstructured object's
// status.conditions[] (e.g. RayServiceGVK's own status, or the fixtures
// setUnstructuredCondition builds for kagent object tests).
const (
	conditionKeyType    = "type"
	conditionKeyStatus  = "status"
	conditionKeyMessage = "message"
)

// rayServiceReadyConditionType is the standard condition type name KubeRay v1.6.2's
// RayService reports overall readiness under.
const rayServiceReadyConditionType = "Ready"

// rayServiceReadyCondition finds the "Ready"-typed entry in a RayService's
// status.conditions[] (a raw []any from unstructured.NestedSlice) and returns its status
// and message.
func rayServiceReadyCondition(conditions []any) (metav1.ConditionStatus, string) {
	for _, c := range conditions {
		entry, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if entry[conditionKeyType] != rayServiceReadyConditionType {
			continue
		}
		status, _ := entry[conditionKeyStatus].(string)
		message, _ := entry[conditionKeyMessage].(string)
		return metav1.ConditionStatus(status), message
	}
	return "", ""
}

func (r *ModelPoolReconciler) reconcileDelete(
	ctx context.Context, pool *platformv1beta1.ModelPool,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(pool, platformv1beta1.Finalizer) {
		return ctrl.Result{}, nil
	}

	inUse, err := r.referencedByManagedAgent(ctx, pool)
	if err != nil {
		return ctrl.Result{}, err
	}
	if inUse {
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing,
			metav1.ConditionFalse, "PoolInUse", "one or more ManagedAgents still reference this pool via spec.model.modelPoolRef")
		if err := r.Status().Update(ctx, pool); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: modelArtifactRequeueInterval}, nil
	}

	controllerutil.RemoveFinalizer(pool, platformv1beta1.Finalizer)
	if err := r.Update(ctx, pool); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// referencedByManagedAgent reports whether any ManagedAgent in pool's namespace still
// pins spec.model.modelPoolRef to it — deletion is blocked while true (PoolInUse) so a
// pool is never yanked out from under an agent actively serving off it.
func (r *ModelPoolReconciler) referencedByManagedAgent(ctx context.Context, pool *platformv1beta1.ModelPool) (bool, error) {
	list := &platformv1beta1.ManagedAgentList{}
	if err := r.List(ctx, list, client.InNamespace(pool.Namespace)); err != nil {
		return false, fmt.Errorf("listing ManagedAgents: %w", err)
	}
	for _, ma := range list.Items {
		if ma.Spec.Model.ModelPoolRef == pool.Name {
			return true, nil
		}
	}
	return false, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ModelPoolReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.ModelPool{}).
		Named("modelpool").
		Complete(r)
}
