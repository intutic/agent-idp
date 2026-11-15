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
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/pipelinerunner"
)

// onboardingTemplateName is the ClusterWorkflowTemplate this reconciler submits every
// ModelArtifact against. A single, fixed template (unlike ModelBuild, which takes an
// arbitrary spec.pipelineRef): onboarding has exactly one shape — verify/publish a single
// source — so there is nothing for a caller to select between.
const onboardingTemplateName = "aidp-model-onboarding"

// modelArtifactRequeueInterval is how often an in-flight onboarding run is re-polled.
// Argo has no push-based status API this operator can watch without adding an Argo Events
// dependency (explicitly out of scope for the MVP per the plan) — this requeue is the
// operator's poll loop for run status.
const modelArtifactRequeueInterval = 5 * time.Second

// ownerKindModelArtifact is the pipelinerunner.OwnerRef.Kind this reconciler stamps on
// every run it submits.
const ownerKindModelArtifact = "ModelArtifact"

// outputKeyLicense is the onboarding Workflow's output-parameter name carrying the
// detected license identifier, evaluated against spec.provenance.licenseGate.
const outputKeyLicense = "license"

// outputKeySHA256 is the onboarding Workflow's output-parameter name carrying the
// observed checksum, evaluated against spec.provenance.sha256.
const outputKeySHA256 = "sha256"

// outputKeyURI is the onboarding Workflow's output-parameter name carrying where the
// artifact is loaded from (s3://<store prefix>, or ollama://<name:tag>), recorded as
// status.uri for the serving engines (pkg/backends/modelsync).
const outputKeyURI = "uri"

// ModelArtifactReconciler reconciles a ModelArtifact object: submits the model-onboarding
// Argo Workflow, then verifies its output checksum against spec.provenance.sha256
// (trust-on-first-use when unset) and evaluates spec.provenance.licenseGate against the
// workflow's detected license, surfacing Verified and LicenseApproved.
type ModelArtifactReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// Runner submits/polls/cancels the onboarding pipeline. Nil disables pipeline
	// reconciliation entirely (finalizer add/remove only) — matches every other
	// optional-external-dependency reconciler in this codebase (e.g.
	// KagentModelReconciler.LiteLLM being nil pre-M7).
	Runner pipelinerunner.Runner
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelartifacts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelartifacts/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelartifacts/finalizers,verbs=update
// +kubebuilder:rbac:groups=argoproj.io,resources=workflows,verbs=get;list;watch;create;update;patch;delete

// Reconcile drives ma toward Verified/LicenseApproved via the configured pipeline Runner.
func (r *ModelArtifactReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ma := &platformv1beta1.ModelArtifact{}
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
		return ctrl.Result{Requeue: true}, nil
	}

	if r.Runner == nil {
		return ctrl.Result{}, nil
	}
	if runFinished(ma.Status.Conditions, platformv1beta1.ConditionVerified, ma.Generation,
		"TrustOnFirstUse", "ChecksumMatched", "ChecksumMismatch", "OnboardingFailed", "OnboardingIncomplete") {
		return ctrl.Result{}, nil
	}

	owner := r.owner(ma)
	ref, found, err := r.Runner.FindByOwner(ctx, owner)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !found {
		return r.submit(ctx, ma, owner)
	}

	phase, message, err := r.Runner.Status(ctx, ref)
	if err != nil {
		return ctrl.Result{}, err
	}

	switch phase {
	case pipelinerunner.PhasePending, pipelinerunner.PhaseRunning:
		ma.Status.Phase = platformv1beta1.PhaseProvisioning
		if err := r.Status().Update(ctx, ma); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: modelArtifactRequeueInterval}, nil
	case pipelinerunner.PhaseFailed:
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionVerified,
			metav1.ConditionFalse, "OnboardingFailed", message)
		ma.Status.Phase = platformv1beta1.PhaseFailed
		return ctrl.Result{}, r.Status().Update(ctx, ma)
	default: // PhaseSucceeded
		return r.reconcileVerification(ctx, ma, ref)
	}
}

func (r *ModelArtifactReconciler) owner(ma *platformv1beta1.ModelArtifact) pipelinerunner.OwnerRef {
	return pipelinerunner.OwnerRef{Kind: ownerKindModelArtifact, Namespace: ma.Namespace, Name: ma.Name, UID: string(ma.UID)}
}

func (r *ModelArtifactReconciler) submit(
	ctx context.Context, ma *platformv1beta1.ModelArtifact, owner pipelinerunner.OwnerRef,
) (ctrl.Result, error) {
	params := map[string]string{
		"source-type":  ma.Spec.Source.Type,
		"source-ref":   ma.Spec.Source.Ref,
		"format":       ma.Spec.Format,
		"quantization": ma.Spec.Quantization,
		// The store prefix the run uploads to: <namespace>/<name> under the model bucket.
		"namespace": ma.Namespace,
		"name":      ma.Name,
	}
	// SubmitOptions{} deliberately empty: model-onboarding pipelines aren't scoped to a
	// specific tenant's own quota in v1 (M12e) — only ModelBuild's fine-tune pipeline is,
	// since that's the one that actually consumes GPU time proportional to
	// Tenant.spec.quotas.maxGPUs. This does NOT mean the pod goes unmanaged by Kueue,
	// though (a wrong assumption this comment originally shipped with, corrected after
	// live verification, M12e): Kueue's LocalQueueDefaulting auto-admits any unlabeled pod
	// in a managed namespace against a LocalQueue literally named "default" when one
	// exists — and charts/agent-idp/templates/kueue/default-queues.yaml always creates
	// exactly that. So an onboarding run still gets a real Kueue Workload and consumes the
	// chart-level fallback queue's shared quota; it just isn't attributed to any one
	// tenant's own ClusterQueue the way a labeled ModelBuild run is.
	if _, err := r.Runner.Submit(ctx, onboardingTemplateName, params, owner, pipelinerunner.SubmitOptions{}); err != nil {
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionVerified,
			metav1.ConditionFalse, "SubmitFailed", err.Error())
		ma.Status.Phase = platformv1beta1.PhaseFailed
		_ = r.Status().Update(ctx, ma)
		return ctrl.Result{}, err
	}
	ma.Status.Phase = platformv1beta1.PhaseProvisioning
	if err := r.Status().Update(ctx, ma); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: modelArtifactRequeueInterval}, nil
}

// reconcileVerification evaluates a Succeeded onboarding run's outputs: the observed
// checksum against spec.provenance.sha256 (recorded trust-on-first-use when unset), then
// the detected license against spec.provenance.licenseGate.
func (r *ModelArtifactReconciler) reconcileVerification(
	ctx context.Context, ma *platformv1beta1.ModelArtifact, ref pipelinerunner.RunRef,
) (ctrl.Result, error) {
	outputs, err := r.Runner.Outputs(ctx, ref)
	if err != nil {
		return ctrl.Result{}, err
	}
	observedSHA256 := outputs[outputKeySHA256]
	license := outputs[outputKeyLicense]
	ma.Status.ObservedSHA256 = observedSHA256
	if uri := outputs[outputKeyURI]; uri != "" {
		ma.Status.URI = uri
	} else {
		// A run that reported no location did not onboard anything the engines can load.
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionVerified,
			metav1.ConditionFalse, "OnboardingIncomplete", "the onboarding run reported no artifact location (uri output)")
		ma.Status.Phase = platformv1beta1.PhaseFailed
		return ctrl.Result{}, r.Status().Update(ctx, ma)
	}

	expected := ma.Spec.Provenance.SHA256
	switch expected {
	case "":
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionVerified,
			metav1.ConditionTrue, "TrustOnFirstUse", "no expected checksum was configured; recorded the observed checksum")
	case observedSHA256:
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionVerified,
			metav1.ConditionTrue, "ChecksumMatched", "")
	default:
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionVerified,
			metav1.ConditionFalse, "ChecksumMismatch",
			fmt.Sprintf("expected sha256 %q, observed %q", expected, observedSHA256))
		ma.Status.Phase = platformv1beta1.PhaseFailed
		return ctrl.Result{}, r.Status().Update(ctx, ma)
	}

	gate := ma.Spec.Provenance.LicenseGate
	allowed := len(gate.Allow) == 0 || slices.Contains(gate.Allow, license)
	switch {
	case allowed:
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionLicenseApproved,
			metav1.ConditionTrue, "LicenseAllowed", "")
	case gate.OnViolation == "warn":
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionLicenseApproved,
			metav1.ConditionTrue, "LicenseWarnedNotBlocked",
			fmt.Sprintf("detected license %q is not in the allow-list %v; onViolation=warn permits it anyway", license, gate.Allow))
	default:
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionLicenseApproved,
			metav1.ConditionFalse, "LicenseBlocked",
			fmt.Sprintf("detected license %q is not in the allow-list %v", license, gate.Allow))
		ma.Status.Phase = platformv1beta1.PhaseFailed
		return ctrl.Result{}, r.Status().Update(ctx, ma)
	}

	ma.Status.Phase = platformv1beta1.PhaseReady
	return ctrl.Result{}, r.Status().Update(ctx, ma)
}

func (r *ModelArtifactReconciler) reconcileDelete(
	ctx context.Context, ma *platformv1beta1.ModelArtifact,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(ma, platformv1beta1.Finalizer) {
		return ctrl.Result{}, nil
	}

	if r.Runner != nil {
		if ref, found, err := r.Runner.FindByOwner(ctx, r.owner(ma)); err == nil && found {
			// Best-effort: Argo's own TTL/retention still GCs an orphaned Workflow even
			// if this cancel is lost to a crash between here and the finalizer removal.
			_ = r.Runner.Cancel(ctx, ref)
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

// SetupWithManager sets up the controller with the Manager.
func (r *ModelArtifactReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.ModelArtifact{}).
		Named("modelartifact").
		Complete(r)
}
