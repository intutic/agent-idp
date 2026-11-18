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

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/aibrix"
	"github.com/intutic/agent-idp/pkg/nim"
)

// servingClassRecheck is how often a class rechecks its provider: an install or removal of AIBrix
// fires no event here.
const servingClassRecheck = 5 * time.Minute

// ServingClassReconciler sets a ServingClass's Ready from what is installed: the APIs its provider
// needs for what the class turns on. It creates nothing.
type ServingClassReconciler struct {
	client.Client
	// Mapper says whether an API (ModelAdapter, PodAutoscaler) is served.
	Mapper meta.RESTMapper
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=servingclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=servingclasses/status,verbs=get;update;patch

// Reconcile sets Ready.
func (r *ServingClassReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	class := &platformv1beta1.ServingClass{}
	if err := r.Get(ctx, req.NamespacedName, class); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	reason, msg, err := r.check(class)
	if err != nil {
		return ctrl.Result{}, err
	}
	status := metav1.ConditionTrue
	if reason != "ProviderInstalled" {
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
	return ctrl.Result{RequeueAfter: servingClassRecheck}, nil
}

// check returns the Ready reason and message: "ProviderInstalled" when the class can serve here.
func (r *ServingClassReconciler) check(class *platformv1beta1.ServingClass) (string, string, error) {
	switch class.Spec.Provider {
	case platformv1beta1.ServingProviderAIBrix:
		a := class.Spec.AIBrix
		if a == nil {
			return "Invalid", "provider aibrix needs spec.aibrix", nil
		}
		needs := map[string]schema.GroupVersionKind{}
		if a.Adapters {
			needs["adapters"] = aibrix.ModelAdapterGVK
		}
		if a.Autoscaler != "" && a.Autoscaler != platformv1beta1.AIBrixAutoscalerNone {
			needs["autoscaler "+a.Autoscaler] = aibrix.PodAutoscalerGVK
		}
		for what, gvk := range needs {
			if _, err := r.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
				if meta.IsNoMatchError(err) {
					return "ProviderNotInstalled", fmt.Sprintf("AIBrix's %s API (%s) is not served here, which %s needs (hack/kind/install-aibrix.sh)",
						gvk.Kind, gvk.Group, what), nil
				}
				return "", "", err
			}
		}
		return "ProviderInstalled", "", nil
	case platformv1beta1.ServingProviderNIM:
		if class.Spec.NIM == nil {
			return "Invalid", "provider nim needs spec.nim", nil
		}
		gvk := nim.NIMServiceGVK
		if _, err := r.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
			if meta.IsNoMatchError(err) {
				return "ProviderNotInstalled", "NVIDIA's NIM Operator (NIMService, apps.nvidia.com) is not installed here (hack/serving/install-nim-operator.sh)", nil
			}
			return "", "", err
		}
		return "ProviderInstalled", "", nil
	}
	return "UnknownProvider", fmt.Sprintf("provider %q is not one this operator runs", class.Spec.Provider), nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ServingClassReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.ServingClass{}).
		Named("servingclass").
		Complete(r)
}
