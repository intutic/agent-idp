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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/pipelinerunner"
)

// ModelBuildReconciler reconciles a ModelBuild object: submits spec.pipelineRef (a
// caller-chosen WorkflowTemplate/ClusterWorkflowTemplate — unlike ModelArtifact's fixed
// onboarding template, a build's shape varies by spec.method) and translates run status
// into TrainingComplete. Publishing spec.exports as new ModelArtifacts once a build
// succeeds is M10b's "export-publish" pipeline, not this reconciler's job — this
// milestone's scope is wiring the run itself, not authoring the fine-tune template content.
type ModelBuildReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// Runner submits/polls/cancels the build pipeline. Nil disables pipeline
	// reconciliation entirely (finalizer add/remove only) — see ModelArtifactReconciler's
	// doc for the pattern this mirrors.
	Runner pipelinerunner.Runner
}

// ownerKindModelBuild is the pipelinerunner.OwnerRef.Kind this reconciler stamps on every
// run it submits.
const ownerKindModelBuild = "ModelBuild"

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelbuilds,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelbuilds/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelbuilds/finalizers,verbs=update

// Reconcile drives mb toward TrainingComplete via the configured pipeline Runner.
func (r *ModelBuildReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	mb := &platformv1alpha1.ModelBuild{}
	if err := r.Get(ctx, req.NamespacedName, mb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !mb.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, mb)
	}

	if !controllerutil.ContainsFinalizer(mb, platformv1alpha1.Finalizer) {
		controllerutil.AddFinalizer(mb, platformv1alpha1.Finalizer)
		if err := r.Update(ctx, mb); err != nil {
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

	owner := r.owner(mb)
	ref, found, err := r.Runner.FindByOwner(ctx, owner)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !found {
		return r.submit(ctx, mb, owner)
	}
	mb.Status.WorkflowRef = ref.Name

	phase, message, err := r.Runner.Status(ctx, ref)
	if err != nil {
		return ctrl.Result{}, err
	}

	switch phase {
	case pipelinerunner.PhasePending, pipelinerunner.PhaseRunning:
		mb.Status.Phase = platformv1alpha1.PhaseProvisioning
		if err := r.Status().Update(ctx, mb); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: modelArtifactRequeueInterval}, nil
	case pipelinerunner.PhaseFailed:
		setCondition(&mb.Status.Conditions, mb.Generation, platformv1alpha1.ConditionTrainingComplete,
			metav1.ConditionFalse, "BuildFailed", message)
		mb.Status.Phase = platformv1alpha1.PhaseFailed
		return ctrl.Result{}, r.Status().Update(ctx, mb)
	default: // PhaseSucceeded
		setCondition(&mb.Status.Conditions, mb.Generation, platformv1alpha1.ConditionTrainingComplete,
			metav1.ConditionTrue, "BuildSucceeded", "")
		mb.Status.Phase = platformv1alpha1.PhaseReady
		return ctrl.Result{}, r.Status().Update(ctx, mb)
	}
}

func (r *ModelBuildReconciler) owner(mb *platformv1alpha1.ModelBuild) pipelinerunner.OwnerRef {
	return pipelinerunner.OwnerRef{Kind: ownerKindModelBuild, Namespace: mb.Namespace, Name: mb.Name}
}

func (r *ModelBuildReconciler) submit(
	ctx context.Context, mb *platformv1alpha1.ModelBuild, owner pipelinerunner.OwnerRef,
) (ctrl.Result, error) {
	params := map[string]string{
		"method":            mb.Spec.Method,
		"base-artifact-ref": mb.Spec.Base.ArtifactRef,
	}
	if mb.Spec.Dataset != nil {
		params["dataset-type"] = mb.Spec.Dataset.Type
		params["dataset-ref"] = mb.Spec.Dataset.Ref
	}

	ref, err := r.Runner.Submit(ctx, mb.Spec.PipelineRef, params, owner)
	if err != nil {
		setCondition(&mb.Status.Conditions, mb.Generation, platformv1alpha1.ConditionTrainingComplete,
			metav1.ConditionFalse, "SubmitFailed", err.Error())
		mb.Status.Phase = platformv1alpha1.PhaseFailed
		_ = r.Status().Update(ctx, mb)
		return ctrl.Result{}, err
	}
	mb.Status.WorkflowRef = ref.Name
	mb.Status.Phase = platformv1alpha1.PhaseProvisioning
	if err := r.Status().Update(ctx, mb); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: modelArtifactRequeueInterval}, nil
}

func (r *ModelBuildReconciler) reconcileDelete(
	ctx context.Context, mb *platformv1alpha1.ModelBuild,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(mb, platformv1alpha1.Finalizer) {
		return ctrl.Result{}, nil
	}

	if r.Runner != nil {
		if ref, found, err := r.Runner.FindByOwner(ctx, r.owner(mb)); err == nil && found {
			_ = r.Runner.Cancel(ctx, ref)
		}
	}

	controllerutil.RemoveFinalizer(mb, platformv1alpha1.Finalizer)
	if err := r.Update(ctx, mb); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ModelBuildReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.ModelBuild{}).
		Named("modelbuild").
		Complete(r)
}
