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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	pkgkueue "github.com/intutic/agent-idp/pkg/kueue"
	argopipeline "github.com/intutic/agent-idp/pkg/pipelinerunner/argo"
	"github.com/intutic/agent-idp/pkg/pipelinerunner/kfp"
)

// pipelineClassRecheck is how often a class rechecks its engine: an engine going up or down
// fires no event here.
const pipelineClassRecheck = time.Minute

// PipelineClassReconciler sets a PipelineClass's Ready from whether its engine answers. It
// creates nothing.
type PipelineClassReconciler struct {
	client.Client
	// Mapper says whether Argo's Workflow API is served.
	Mapper meta.RESTMapper
	// Kubeflow builds the runner a kubeflow-pipelines class's builds use; nil uses
	// KubeflowRunner.
	Kubeflow func(*platformv1beta1.PipelineClassKubeflow) *kfp.Runner

	// Applier, KueueEnabled and DefaultKueueQueue: with Kueue on, a kubeflow-pipelines class
	// gets the fallback LocalQueue (DefaultKueueQueue) in its namespace, which builds with no
	// tenant are labelled with; without it their pods would wait gated forever.
	Applier           *Applier
	KueueEnabled      bool
	DefaultKueueQueue string
}

// KubeflowRunner is the runner for a kubeflow-pipelines class's builds.
func KubeflowRunner(k *platformv1beta1.PipelineClassKubeflow) *kfp.Runner {
	return &kfp.Runner{Endpoint: k.Endpoint, Parameters: k.Parameters}
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=pipelineclasses,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=pipelineclasses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=pipelineclasses/finalizers,verbs=update
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelbuilds,verbs=get;list;watch

// Reconcile sets Ready.
func (r *PipelineClassReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	class := &platformv1beta1.PipelineClass{}
	if err := r.Get(ctx, req.NamespacedName, class); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// A class stays while builds name it: deleting one cancels its run through the class.
	if !class.DeletionTimestamp.IsZero() {
		builds, err := r.builds(ctx, class.Name)
		if err != nil {
			return ctrl.Result{}, err
		}
		if len(builds) > 0 {
			logf.FromContext(ctx).Info("Kept PipelineClass while ModelBuilds name it", "builds", builds)
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		if controllerutil.RemoveFinalizer(class, platformv1beta1.Finalizer) {
			return ctrl.Result{}, r.Update(ctx, class)
		}
		return ctrl.Result{}, nil
	}
	if controllerutil.AddFinalizer(class, platformv1beta1.Finalizer) {
		if err := r.Update(ctx, class); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.fallbackQueue(ctx, class); err != nil {
		return ctrl.Result{}, err
	}
	reason, msg, err := r.check(ctx, class)
	if err != nil {
		return ctrl.Result{}, err
	}
	status := metav1.ConditionTrue
	if reason != "ProviderReady" {
		status = metav1.ConditionFalse
	}
	before := class.Status.DeepCopy()
	setCondition(&class.Status.Conditions, class.Generation, "Ready", status, reason, msg)
	class.Status.ObservedGeneration = class.Generation
	if !equalStatus(&platformv1beta1.SandboxClassStatus{Conditions: before.Conditions, ObservedGeneration: before.ObservedGeneration},
		&platformv1beta1.SandboxClassStatus{Conditions: class.Status.Conditions, ObservedGeneration: class.Status.ObservedGeneration}) {
		if err := r.Status().Update(ctx, class); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: pipelineClassRecheck}, nil
}

// builds lists the ModelBuilds (namespace/name) that name the class.
func (r *PipelineClassReconciler) builds(ctx context.Context, name string) ([]string, error) {
	var list platformv1beta1.ModelBuildList
	if err := r.List(ctx, &list); err != nil {
		return nil, err
	}
	var out []string
	for _, mb := range list.Items {
		if mb.Spec.PipelineClassName == name {
			out = append(out, mb.Namespace+"/"+mb.Name)
		}
	}
	return out, nil
}

// fallbackQueue applies the fallback LocalQueue in a kubeflow-pipelines class's namespace, once
// that namespace exists (Kubeflow is installed).
func (r *PipelineClassReconciler) fallbackQueue(ctx context.Context, class *platformv1beta1.PipelineClass) error {
	k := class.Spec.KubeflowPipelines
	if !r.KueueEnabled || r.Applier == nil || r.DefaultKueueQueue == "" || k == nil {
		return nil
	}
	ns := k.Namespace
	if ns == "" {
		ns = defaultKubeflowNamespace
	}
	if err := r.Get(ctx, client.ObjectKey{Name: ns}, &corev1.Namespace{}); err != nil {
		return client.IgnoreNotFound(err)
	}
	lq := &unstructured.Unstructured{}
	lq.SetGroupVersionKind(pkgkueue.LocalQueueGVK)
	lq.SetName(r.DefaultKueueQueue)
	lq.SetNamespace(ns)
	_ = unstructured.SetNestedField(lq.Object, r.DefaultKueueQueue, "spec", "clusterQueue")
	if err := r.Applier.Apply(ctx, lq, class); err != nil {
		return fmt.Errorf("applying the fallback LocalQueue in %s: %w", ns, err)
	}
	return nil
}

// check returns the Ready reason and message: "ProviderReady" when the class's engine answers.
func (r *PipelineClassReconciler) check(ctx context.Context, class *platformv1beta1.PipelineClass) (string, string, error) {
	switch class.Spec.Provider {
	case platformv1beta1.PipelineProviderArgo:
		gvk := argopipeline.WorkflowGVK
		if _, err := r.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
			if meta.IsNoMatchError(err) {
				return "ProviderNotInstalled", "Argo Workflows' Workflow API (argoproj.io) is not served here", nil
			}
			return "", "", err
		}
		return "ProviderReady", "", nil
	case platformv1beta1.PipelineProviderKubeflow:
		k := class.Spec.KubeflowPipelines
		if k == nil {
			return "Invalid", "provider kubeflow-pipelines needs spec.kubeflowPipelines", nil
		}
		if err := r.kubeflow(k).Healthy(ctx); err != nil {
			return "ProviderUnreachable", fmt.Sprintf("Kubeflow Pipelines at %s did not answer its health check: %v", k.Endpoint, err), nil
		}
		return "ProviderReady", "", nil
	}
	return "UnknownProvider", fmt.Sprintf("provider %q is not one this operator runs", class.Spec.Provider), nil
}

func (r *PipelineClassReconciler) kubeflow(k *platformv1beta1.PipelineClassKubeflow) *kfp.Runner {
	if r.Kubeflow != nil {
		return r.Kubeflow(k)
	}
	return KubeflowRunner(k)
}

// SetupWithManager sets up the controller with the Manager.
func (r *PipelineClassReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.PipelineClass{}).
		Named("pipelineclass").
		Complete(r)
}
