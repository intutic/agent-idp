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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/litellm"
)

// conditionLiteLLMTeamReady tracks whether a Tenant's LiteLLM team exists and matches its
// current quotas. Not one of the shared Condition* constants in common_types.go because it
// is specific to Tenant, not the six-facet ManagedAgent taxonomy those serve.
const conditionLiteLLMTeamReady = "LiteLLMTeamReady"

// TenantReconciler reconciles a Tenant object: the M7 routersync half of the provider
// router, ensuring every Tenant has a matching LiteLLM team (see pkg/litellm's doc) so
// ManagedAgent virtual keys (KagentModelReconciler.ensureVirtualKey) can attribute spend to
// it and inherit its budget rollup.
type TenantReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// LiteLLM is the M7 provider-router client. Nil disables team sync entirely — Tenant
	// reconciliation becomes a no-op finalizer/status pass, matching every other
	// LiteLLM-optional path in this codebase (see KagentModelReconciler's doc).
	LiteLLM *litellm.Client
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=tenants,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=tenants/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=tenants/finalizers,verbs=update

// Reconcile converges tenant.Spec.Quotas.MaxUSDPerDay into a matching LiteLLM team, and
// removes it on deletion.
func (r *TenantReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	tenant := &platformv1alpha1.Tenant{}
	if err := r.Get(ctx, req.NamespacedName, tenant); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !tenant.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, tenant)
	}

	if !controllerutil.ContainsFinalizer(tenant, platformv1alpha1.Finalizer) {
		controllerutil.AddFinalizer(tenant, platformv1alpha1.Finalizer)
		if err := r.Update(ctx, tenant); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	if r.LiteLLM == nil {
		return ctrl.Result{}, nil
	}

	var budget *float64
	if q := tenant.Spec.Quotas.MaxUSDPerDay; q != nil {
		v := q.AsApproximateFloat64()
		budget = &v
	}

	teamID := litellm.TeamID(tenant.Name)
	if _, err := r.LiteLLM.EnsureTeam(ctx, teamID, tenant.Name, budget, nil); err != nil {
		setCondition(&tenant.Status.Conditions, tenant.Generation, conditionLiteLLMTeamReady,
			metav1.ConditionFalse, "EnsureTeamFailed", err.Error())
		if statusErr := r.Status().Update(ctx, tenant); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, fmt.Errorf("ensuring LiteLLM team %q: %w", teamID, err)
	}

	setCondition(&tenant.Status.Conditions, tenant.Generation, conditionLiteLLMTeamReady, metav1.ConditionTrue, "TeamSynced", "")
	if err := r.Status().Update(ctx, tenant); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *TenantReconciler) reconcileDelete(ctx context.Context, tenant *platformv1alpha1.Tenant) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(tenant, platformv1alpha1.Finalizer) {
		return ctrl.Result{}, nil
	}

	if r.LiteLLM != nil {
		if err := r.LiteLLM.DeleteTeam(ctx, litellm.TeamID(tenant.Name)); err != nil {
			return ctrl.Result{}, fmt.Errorf("deleting LiteLLM team: %w", err)
		}
	}

	controllerutil.RemoveFinalizer(tenant, platformv1alpha1.Finalizer)
	if err := r.Update(ctx, tenant); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *TenantReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.Tenant{}).
		Named("tenant").
		Complete(r)
}
