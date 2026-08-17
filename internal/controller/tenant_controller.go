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
	pkgkueue "github.com/ishangupta-ds/agent-idp/pkg/kueue"
	"github.com/ishangupta-ds/agent-idp/pkg/litellm"
)

// conditionLiteLLMTeamReady tracks whether a Tenant's LiteLLM team exists and matches its
// current quotas. Not one of the shared Condition* constants in common_types.go because it
// is specific to Tenant, not the six-facet ManagedAgent taxonomy those serve.
const conditionLiteLLMTeamReady = "LiteLLMTeamReady"

// conditionKueueQueuesReady tracks whether a Tenant's per-tenant Kueue ClusterQueue/
// LocalQueue pair exists (M12e) — see pkg/kueue's package doc for what these actually
// gate (Argo fine-tune Workflow pods only, never ModelPool/RayService serving).
const conditionKueueQueuesReady = "KueueQueuesReady"

// defaultKueueFlavorName matches charts/agent-idp/values.yaml's kueue.flavorName default
// — used when KueueFlavorName is left unset, the same override-with-built-in-default
// pattern as ModelPoolReconciler's rayServeImage()/rayVersion() methods.
const defaultKueueFlavorName = "default-flavor"

// TenantReconciler reconciles a Tenant object: the M7 routersync half of the provider
// router, ensuring every Tenant has a matching LiteLLM team (see pkg/litellm's doc) so
// ManagedAgent virtual keys (ensureLiteLLMVirtualKeySecret) can attribute spend to
// it and inherit its budget rollup. M12e additionally syncs a per-tenant Kueue
// ClusterQueue/LocalQueue pair enforcing tenant.Spec.Quotas.MaxGPUs — a real,
// previously-unenforced CRD field (see pkg/kueue's package doc).
type TenantReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// LiteLLM is the M7 provider-router client. Nil disables team sync entirely — Tenant
	// reconciliation becomes a no-op finalizer/status pass, matching every other
	// LiteLLM-optional path in this codebase (see KagentModelReconciler's doc).
	LiteLLM *litellm.Client

	// Applier issues the SSA patches for this reconciler's own owned children (the Kueue
	// ClusterQueue/LocalQueue pair) — nil alongside KueueEnabled=false disables Kueue sync
	// entirely, the same optional-facet posture as LiteLLM above.
	Applier *Applier
	// KueueEnabled gates Kueue queue sync independently of charts/agent-idp's own
	// kueue.enabled chart-level gate (which only controls the chart's tenant-less
	// fallback queue) — see values.yaml's kueue block for why the two are separate knobs.
	// In practice KueueFlavorName must name a ResourceFlavor that already exists (the
	// chart creates one when kueue.enabled=true; nothing here creates one itself, since a
	// shared cluster-scoped ResourceFlavor isn't any single Tenant's object to own).
	KueueEnabled bool
	// KueueFlavorName is the ResourceFlavor every per-tenant ClusterQueue references.
	KueueFlavorName string
	// PipelinesNamespace is where every per-tenant LocalQueue is created — always the
	// shared Argo fine-tune pipelines namespace (every Workflow this operator submits
	// runs there regardless of which tenant triggered it — see
	// pkg/pipelinerunner/argo.DefaultNamespace), never a tenant's own namespace.
	PipelinesNamespace string
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=tenants,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=tenants/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=tenants/finalizers,verbs=update
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=clusterqueues;localqueues,verbs=get;list;watch;create;update;patch;delete

// Reconcile converges tenant.Spec.Quotas.MaxUSDPerDay into a matching LiteLLM team and
// tenant.Spec.Quotas.MaxGPUs into a per-tenant Kueue ClusterQueue/LocalQueue pair (M12e),
// and removes the LiteLLM team on deletion (Kueue's pair is owner-ref garbage collected —
// no finalizer work needed for it).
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

	if r.KueueEnabled && r.Applier != nil {
		if err := r.syncKueueQueues(ctx, tenant); err != nil {
			setCondition(&tenant.Status.Conditions, tenant.Generation, conditionKueueQueuesReady,
				metav1.ConditionFalse, "QueueApplyFailed", err.Error())
			if statusErr := r.Status().Update(ctx, tenant); statusErr != nil {
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{}, fmt.Errorf("syncing Kueue queues for tenant %q: %w", tenant.Name, err)
		}
		setCondition(&tenant.Status.Conditions, tenant.Generation, conditionKueueQueuesReady,
			metav1.ConditionTrue, "QueuesSynced", "")
		if err := r.Status().Update(ctx, tenant); err != nil {
			return ctrl.Result{}, err
		}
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

// syncKueueQueues applies tenant's ClusterQueue and LocalQueue, owned by tenant so
// deleting the Tenant garbage-collects both — a ClusterQueue (cluster-scoped) and a
// LocalQueue (namespaced) can each carry a cluster-scoped owner reference without a scope
// mismatch; only the reverse (a cluster-scoped object owned by a namespaced one) is
// disallowed by the API server.
func (r *TenantReconciler) kueueFlavorName() string {
	if r.KueueFlavorName != "" {
		return r.KueueFlavorName
	}
	return defaultKueueFlavorName
}

func (r *TenantReconciler) syncKueueQueues(ctx context.Context, tenant *platformv1alpha1.Tenant) error {
	cq := pkgkueue.BuildClusterQueue(tenant, r.kueueFlavorName())
	if err := r.Applier.Apply(ctx, cq, tenant); err != nil {
		return fmt.Errorf("applying ClusterQueue %q: %w", cq.GetName(), err)
	}
	lq := pkgkueue.BuildLocalQueue(tenant, r.PipelinesNamespace)
	if err := r.Applier.Apply(ctx, lq, tenant); err != nil {
		return fmt.Errorf("applying LocalQueue %q: %w", lq.GetName(), err)
	}
	return nil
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
