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
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/fleet"
	pkgkueue "github.com/intutic/agent-idp/pkg/kueue"
	"github.com/intutic/agent-idp/pkg/litellm"
)

// conditionLiteLLMTeamReady tracks whether a Tenant's LiteLLM team exists and matches its
// current quotas. Not one of the shared Condition* constants in common_types.go because it
// is specific to Tenant, not the six-facet ManagedAgent taxonomy those serve.
const conditionLiteLLMTeamReady = "LiteLLMTeamReady"

// conditionKueueQueuesReady tracks whether a Tenant's per-tenant Kueue ClusterQueue/
// LocalQueue pair exists (M12e) — see pkg/kueue's package doc for what these actually
// gate (Argo fine-tune Workflow pods only, never ModelPool/RayService serving).
const conditionKueueQueuesReady = "KueueQueuesReady"

// conditionClusterIsolationReady tracks, for a Tenant with isolationMode=cluster, whether at
// least one managed cluster is actually reserved for it: a member of spec.placement.clusterSet
// that claims tenant.agentidp.io=<name>. It is the tenant-level answer to "where do my agents
// run?" — status.reservedClusters is the list — and it turns False the moment the fleet stops
// agreeing, before any agent is affected. Absent on namespace-isolated tenants.
const conditionClusterIsolationReady = "ClusterIsolationReady"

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
	// SystemNamespace is where a cluster-isolated tenant's reservation Placement (and the
	// ManagedClusterSetBinding it needs) lives: a Tenant is cluster-scoped, OCM Placements are
	// not, and the operator's own namespace is the one place a tenant-level object has no
	// tenant namespace to be confused with. Defaults to defaultSystemNamespace.
	SystemNamespace string
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=tenants,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=tenants/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=tenants/finalizers,verbs=update
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=clusterqueues;localqueues,verbs=get;list;watch;create;update;patch;delete

// Reconcile converges tenant.Spec.Quotas.MaxUSDPerDay into a matching LiteLLM team and
// tenant.Spec.Quotas.MaxGPUs into a per-tenant Kueue ClusterQueue/LocalQueue pair (M12e),
// reports which fleet clusters a cluster-isolated tenant has reserved (syncClusterIsolation),
// and removes the LiteLLM team on deletion (Kueue's pair and the reservation Placement are
// owner-ref garbage collected — no finalizer work needed for them).
func (r *TenantReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	tenant := &platformv1beta1.Tenant{}
	if err := r.Get(ctx, req.NamespacedName, tenant); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !tenant.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, tenant)
	}

	if !controllerutil.ContainsFinalizer(tenant, platformv1beta1.Finalizer) {
		controllerutil.AddFinalizer(tenant, platformv1beta1.Finalizer)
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

	result, err := r.syncClusterIsolation(ctx, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}

	if r.LiteLLM == nil {
		return result, nil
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
	return result, nil
}

func (r *TenantReconciler) systemNamespace() string {
	if r.SystemNamespace != "" {
		return r.SystemNamespace
	}
	return defaultSystemNamespace
}

// syncClusterIsolation keeps a cluster-isolated tenant's reservation Placement — in the
// operator's namespace, selecting every member of spec.placement.clusterSet that claims
// tenant.agentidp.io=<name> — and folds its decisions into status.reservedClusters and the
// ClusterIsolationReady condition. Nothing is placed by it: agents get their own Placements
// (reconcilePlaced), constrained the same way. This one exists so the tenant, not an agent, is
// where "which clusters are mine" can be read and audited, and so an empty reservation is
// visible before the first agent is denied for it.
//
// Decisions are polled at placedRequeueInterval rather than watched, for the same reason
// reconcilePlaced polls: a watch on an OCM kind would keep the manager from starting on
// clusters without OCM, and this controller must run everywhere.
//
// A namespace-isolated tenant gets the reverse: any Placement left from an earlier cluster
// mode is deleted and the condition removed, so status never claims a reservation the spec no
// longer asks for.
func (r *TenantReconciler) syncClusterIsolation(ctx context.Context, tenant *platformv1beta1.Tenant) (ctrl.Result, error) {
	placementObj := &unstructured.Unstructured{}
	placementObj.SetGroupVersionKind(fleet.PlacementGVK)
	placementObj.SetNamespace(r.systemNamespace())
	placementObj.SetName(fleet.TenantPlacementName(tenant.Name))

	if tenant.Spec.IsolationMode != platformv1beta1.IsolationModeCluster || tenant.Spec.Placement == nil {
		if err := r.Delete(ctx, placementObj); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return ctrl.Result{}, fmt.Errorf("removing stale reservation Placement: %w", err)
		}
		if tenant.Status.ReservedClusters == nil && meta.FindStatusCondition(tenant.Status.Conditions, conditionClusterIsolationReady) == nil {
			return ctrl.Result{}, nil
		}
		tenant.Status.ReservedClusters = nil
		meta.RemoveStatusCondition(&tenant.Status.Conditions, conditionClusterIsolationReady)
		return ctrl.Result{}, r.Status().Update(ctx, tenant)
	}

	finish := func(status metav1.ConditionStatus, reason, message string, clusters []string) (ctrl.Result, error) {
		tenant.Status.ReservedClusters = clusters
		setCondition(&tenant.Status.Conditions, tenant.Generation, conditionClusterIsolationReady, status, reason, message)
		if err := r.Status().Update(ctx, tenant); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: placedRequeueInterval}, nil
	}

	clusterSet := tenant.Spec.Placement.ClusterSet
	if r.Applier == nil {
		return finish(metav1.ConditionUnknown, "ApplierUnavailable", "this operator instance cannot apply fleet objects", nil)
	}
	// The binding is shared with anything else in the system namespace that binds this set,
	// so it carries no owner — the same posture as reconcilePlaced's per-namespace binding.
	if err := r.Applier.Apply(ctx, fleet.BuildClusterSetBinding(r.systemNamespace(), clusterSet), nil); err != nil {
		if meta.IsNoMatchError(err) {
			// No OCM here. On a spoke the reservation is the hub's to verify; on a lone cluster
			// there is nothing to reserve. Either way, say so rather than fail.
			return finish(metav1.ConditionUnknown, "FleetUnavailable",
				"the OCM Placement API is not served on this cluster; reservation is verified on the fleet hub", nil)
		}
		return finish(metav1.ConditionFalse, "FleetUnavailable", fmt.Sprintf("binding ClusterSet %q: %v", clusterSet, err), nil)
	}
	desired := fleet.BuildPlacement(r.systemNamespace(), placementObj.GetName(), clusterSet, 0,
		[]fleet.ClaimRequirement{fleet.TenantClaimRequirement(tenant.Name)})
	if err := r.Applier.Apply(ctx, desired, tenant); err != nil {
		return finish(metav1.ConditionFalse, "FleetUnavailable", fmt.Sprintf("applying reservation Placement: %v", err), nil)
	}

	decisions := &unstructured.UnstructuredList{}
	decisions.SetGroupVersionKind(fleet.PlacementDecisionGVK.GroupVersion().WithKind("PlacementDecisionList"))
	if err := r.List(ctx, decisions, client.InNamespace(r.systemNamespace()),
		client.MatchingLabels{fleet.PlacementLabel: placementObj.GetName()}); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing PlacementDecisions: %w", err)
	}
	clusters := fleet.DecidedClusters(decisions.Items)
	if len(clusters) == 0 {
		return finish(metav1.ConditionFalse, "NoReservedClusters",
			fmt.Sprintf("no cluster in ClusterSet %q claims %s=%s", clusterSet, fleet.TenantClaim, tenant.Name), nil)
	}
	return finish(metav1.ConditionTrue, "ClustersReserved", "reserved: "+strings.Join(clusters, ", "), clusters)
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

func (r *TenantReconciler) syncKueueQueues(ctx context.Context, tenant *platformv1beta1.Tenant) error {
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

func (r *TenantReconciler) reconcileDelete(ctx context.Context, tenant *platformv1beta1.Tenant) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(tenant, platformv1beta1.Finalizer) {
		return ctrl.Result{}, nil
	}

	if r.LiteLLM != nil {
		if err := r.LiteLLM.DeleteTeam(ctx, litellm.TeamID(tenant.Name)); err != nil {
			return ctrl.Result{}, fmt.Errorf("deleting LiteLLM team: %w", err)
		}
	}

	controllerutil.RemoveFinalizer(tenant, platformv1beta1.Finalizer)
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
		For(&platformv1beta1.Tenant{}).
		Named("tenant").
		Complete(r)
}
