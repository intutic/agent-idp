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
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/fleet"
	"github.com/intutic/agent-idp/pkg/kai"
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

// conditionKAIQueueReady tracks whether a Tenant's KAI Scheduler Queue exists (M66): its
// ModelPools' pods schedule in it when serving pods go to KAI, its GPUs held to maxGPUs.
const conditionKAIQueueReady = "KAIQueueReady"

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
	// MultiKueueCheck names the MultiKueue AdmissionCheck when this cluster is a MultiKueue
	// manager (M23j): each tenant then also gets its MultiKueue queues, here and on the workers.
	// MultiKueueWorkerQueue is the ClusterQueue on each worker its LocalQueues point at.
	MultiKueueCheck       string
	MultiKueueWorkerQueue string
	// Karmada reaches the Karmada control plane, for MultiKueue workers that are Karmada members
	// rather than OCM ManagedClusters; nil when the hub has no Karmada backend.
	Karmada *KarmadaConnection
	// KAIParentQueue, when set (serving pods go to KAI Scheduler), is the KAI Queue each
	// tenant's own Queue sits under (the chart's kai.parentQueue). Empty makes none.
	KAIParentQueue string
	// PipelinesNamespace is where every per-tenant LocalQueue is created — the shared Argo
	// fine-tune pipelines namespace (every Workflow this operator submits runs there
	// regardless of which tenant triggered it — see pkg/pipelinerunner/argo.DefaultNamespace),
	// never a tenant's own namespace — and, beside it, each kubeflow-pipelines PipelineClass's
	// namespace (queueNamespaces).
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
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=fleetclusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=clusterqueues;localqueues,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=admissionchecks;multikueueconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=managedclusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=scheduling.run.ai,resources=queues,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=pipelineclasses,verbs=get;list;watch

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

	if r.KAIParentQueue == "" && meta.FindStatusCondition(tenant.Status.Conditions, conditionKAIQueueReady) != nil {
		// Serving pods left KAI: the condition no longer says anything.
		meta.RemoveStatusCondition(&tenant.Status.Conditions, conditionKAIQueueReady)
		if err := r.Status().Update(ctx, tenant); err != nil {
			return ctrl.Result{}, err
		}
	}
	if r.KAIParentQueue != "" && r.Applier != nil {
		q := kai.BuildTenantQueue(tenant, r.KAIParentQueue)
		if err := r.Applier.Apply(ctx, q, tenant); err != nil {
			setCondition(&tenant.Status.Conditions, tenant.Generation, conditionKAIQueueReady,
				metav1.ConditionFalse, "QueueApplyFailed", err.Error())
			if statusErr := r.Status().Update(ctx, tenant); statusErr != nil {
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{}, fmt.Errorf("applying KAI Queue %q for tenant %q: %w", q.GetName(), tenant.Name, err)
		}
		setCondition(&tenant.Status.Conditions, tenant.Generation, conditionKAIQueueReady, metav1.ConditionTrue, "QueueSynced",
			fmt.Sprintf("KAI Queue %s under %s, GPUs held to maxGPUs (%d)", q.GetName(), r.KAIParentQueue, tenant.Spec.Quotas.MaxGPUs))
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

// syncClusterIsolation reports which member clusters a cluster-isolated tenant has reserved: the
// Ready FleetClusters whose spec.tenant names it, in status.reservedClusters and the
// ClusterIsolationReady condition. Nothing is placed by it; the scheduler reads the same records
// (scheduleFleet). It exists so the tenant is where "which clusters are mine" can be read and
// audited, and so an empty reservation is visible before the first agent waits on it.
//
// A namespace-isolated tenant gets the reverse: the condition and list are removed, so status
// never claims a reservation the spec no longer asks for. Either way the Placement releases
// before Fleet v2 created for the tenant is removed.
func (r *TenantReconciler) syncClusterIsolation(ctx context.Context, tenant *platformv1beta1.Tenant) (ctrl.Result, error) {
	legacy := &unstructured.Unstructured{}
	legacy.SetGroupVersionKind(fleet.PlacementGVK)
	legacy.SetNamespace(r.systemNamespace())
	legacy.SetName(fleet.TenantPlacementName(tenant.Name))
	if err := r.Delete(ctx, legacy); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return ctrl.Result{}, fmt.Errorf("removing the pre-Fleet-v2 reservation Placement: %w", err)
	}

	if tenant.Spec.IsolationMode != platformv1beta1.IsolationModeCluster {
		if tenant.Status.ReservedClusters == nil && meta.FindStatusCondition(tenant.Status.Conditions, conditionClusterIsolationReady) == nil {
			return ctrl.Result{}, nil
		}
		tenant.Status.ReservedClusters = nil
		meta.RemoveStatusCondition(&tenant.Status.Conditions, conditionClusterIsolationReady)
		return ctrl.Result{}, r.Status().Update(ctx, tenant)
	}

	var members platformv1beta1.FleetClusterList
	if err := r.List(ctx, &members); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing FleetClusters: %w", err)
	}
	var clusters, notReady []string
	for i := range members.Items {
		fc := &members.Items[i]
		if fc.Spec.Tenant != tenant.Name {
			continue
		}
		if meta.IsStatusConditionTrue(fc.Status.Conditions, platformv1beta1.ConditionReady) {
			clusters = append(clusters, fc.Name)
		} else {
			notReady = append(notReady, fc.Name)
		}
	}
	slices.Sort(clusters)
	status, reason, message := metav1.ConditionTrue, "ClustersReserved", "reserved: "+strings.Join(clusters, ", ")
	if len(clusters) == 0 {
		status, reason, message = metav1.ConditionFalse, "NoReservedClusters",
			fmt.Sprintf("no Ready FleetCluster is reserved for tenant %s (spec.tenant)", tenant.Name)
		if len(notReady) > 0 {
			slices.Sort(notReady)
			message += "; reserved but not Ready: " + strings.Join(notReady, ", ")
		}
	}
	tenant.Status.ReservedClusters = clusters
	setCondition(&tenant.Status.Conditions, tenant.Generation, conditionClusterIsolationReady, status, reason, message)
	if err := r.Status().Update(ctx, tenant); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: placedRequeueInterval}, nil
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
	namespaces, mkNamespaces, err := r.queueNamespaces(ctx)
	if err != nil {
		return err
	}
	for _, ns := range namespaces {
		lq := pkgkueue.BuildLocalQueue(tenant, ns)
		if err := r.Applier.Apply(ctx, lq, tenant); err != nil {
			return fmt.Errorf("applying LocalQueue %q in %s: %w", lq.GetName(), ns, err)
		}
	}
	if r.MultiKueueCheck == "" {
		return nil
	}
	return r.syncMultiKueueQueues(ctx, tenant, mkNamespaces)
}

// syncMultiKueueQueues makes a tenant's MultiKueue queues where this cluster is a MultiKueue
// manager (M23j): the ClusterQueue tenant-<name>-mk (the tenant's quota and the admission check),
// its LocalQueue in each multiKueue kueue-job class's namespace, and on each worker cluster the
// admission check's MultiKueueConfig names (an OCM ManagedCluster), through a ManifestWork, the
// same namespaces and LocalQueue, which Kueue needs there to run a dispatched build; on each worker
// that is a Karmada member instead, the same through Karmada (syncKarmadaWorkerQueues). A worker
// that left the config loses its queues.
func (r *TenantReconciler) syncMultiKueueQueues(ctx context.Context, tenant *platformv1beta1.Tenant, namespaces []string) error {
	cq := pkgkueue.BuildMultiKueueClusterQueue(tenant, r.kueueFlavorName(), r.MultiKueueCheck)
	if err := r.Applier.Apply(ctx, cq, tenant); err != nil {
		return fmt.Errorf("applying ClusterQueue %q: %w", cq.GetName(), err)
	}
	name := pkgkueue.MultiKueueQueueName(tenant.Name)
	for _, ns := range namespaces {
		lq := pkgkueue.BuildNamedLocalQueue(name, ns, name)
		if err := r.Applier.Apply(ctx, lq, tenant); err != nil {
			return fmt.Errorf("applying LocalQueue %q in %s: %w", name, ns, err)
		}
	}
	workers, err := r.multiKueueWorkers(ctx)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	var karmadaWorkers []string
	if len(namespaces) > 0 {
		for _, cluster := range workers {
			// A worker that is no OCM ManagedCluster is a Karmada member, or else provisioned by hand.
			ocm, err := r.isOCMCluster(ctx, cluster)
			if err != nil {
				return err
			}
			if !ocm {
				member, err := r.isKarmadaMember(ctx, cluster)
				if err != nil {
					return err
				}
				if member {
					karmadaWorkers = append(karmadaWorkers, cluster)
				}
				continue
			}
			w := pkgkueue.BuildWorkerQueuesWork(cluster, tenant.Name, namespaces, cmp.Or(r.MultiKueueWorkerQueue, defaultMultiKueueWorkerQueue))
			w.SetLabels(map[string]string{labelMultiKueueTenant: tenant.Name})
			if err := r.Applier.Apply(ctx, w, tenant); err != nil {
				return fmt.Errorf("applying the worker queues for %s on %s: %w", tenant.Name, cluster, err)
			}
			keep[cluster] = true
		}
	}
	works := &unstructured.UnstructuredList{}
	works.SetGroupVersionKind(pkgkueue.ManifestWorkGVK.GroupVersion().WithKind("ManifestWorkList"))
	if err := r.List(ctx, works, client.MatchingLabels{labelMultiKueueTenant: tenant.Name}); err != nil && !meta.IsNoMatchError(err) {
		return fmt.Errorf("listing the tenant's worker queue works: %w", err)
	}
	for i := range works.Items {
		if w := &works.Items[i]; !keep[w.GetNamespace()] {
			if err := r.Delete(ctx, w); client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("removing the worker queues on %s: %w", w.GetNamespace(), err)
			}
		}
	}
	k, err := r.Karmada.Client(ctx)
	if err != nil || k == nil {
		return err
	}
	return syncKarmadaWorkerQueues(ctx, k, r.Scheme, tenant.Name, namespaces, karmadaWorkers,
		cmp.Or(r.MultiKueueWorkerQueue, defaultMultiKueueWorkerQueue))
}

// isOCMCluster reports whether cluster is an OCM ManagedCluster of this hub, with its namespace
// here and live. Not the namespace alone: one OCM left terminating (a fleet torn down, its
// ManifestWorks' finalizers unanswered) took the Karmada lane's workers for OCM ones (2026-11-29).
func (r *TenantReconciler) isOCMCluster(ctx context.Context, cluster string) (bool, error) {
	mc := &unstructured.Unstructured{}
	mc.SetGroupVersionKind(fleet.ManagedClusterGVK)
	if err := r.Get(ctx, client.ObjectKey{Name: cluster}, mc); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, client.ObjectKey{Name: cluster}, ns); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return mc.GetDeletionTimestamp().IsZero() && ns.DeletionTimestamp.IsZero(), nil
}

// isKarmadaMember reports whether cluster is a member of the hub's Karmada control plane.
func (r *TenantReconciler) isKarmadaMember(ctx context.Context, cluster string) (bool, error) {
	if r.Karmada == nil {
		return false, nil
	}
	k, err := r.Karmada.Client(ctx)
	if err != nil || k == nil {
		return false, err
	}
	c := &unstructured.Unstructured{}
	c.SetGroupVersionKind(fleet.KarmadaClusterGVK)
	switch err := k.Get(ctx, client.ObjectKey{Name: cluster}, c); {
	case err == nil:
		return true, nil
	case apierrors.IsNotFound(err):
		return false, nil
	default:
		return false, fmt.Errorf("reading Karmada Cluster %s: %w", cluster, err)
	}
}

// syncKarmadaWorkerQueues, on Karmada control plane k, gives a tenant's MultiKueue workers that are Karmada members its queues:
// on the Karmada control plane, each namespace (Karmada syncs namespaces to every member) and the
// tenant's MultiKueue LocalQueue in it, with a PropagationPolicy naming exactly those members. With
// no such worker left, or the tenant gone, the templates are deleted, which removes the members'
// copies (Karmada keeps what a deleted policy alone propagated). Namespaces are shared and stay.
func syncKarmadaWorkerQueues(ctx context.Context, k client.Client, scheme *runtime.Scheme, tenant string, namespaces, clusters []string,
	workerQueue string) error {
	name := pkgkueue.MultiKueueQueueName(tenant)
	labels := map[string]string{labelMultiKueueTenant: tenant}
	keep := map[string]bool{}
	if len(clusters) > 0 {
		applier := NewApplier(k, scheme)
		for _, ns := range namespaces {
			if err := applier.Apply(ctx, &corev1.Namespace{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
				ObjectMeta: metav1.ObjectMeta{Name: ns}}, nil); err != nil {
				return fmt.Errorf("applying namespace %s on Karmada: %w", ns, err)
			}
			for _, obj := range []*unstructured.Unstructured{
				pkgkueue.BuildNamedLocalQueue(name, ns, workerQueue),
				pkgkueue.BuildWorkerQueuesPolicy(tenant, ns, clusters),
			} {
				obj.SetLabels(labels)
				if err := applier.Apply(ctx, obj, nil); err != nil {
					if meta.IsNoMatchError(err) {
						return fmt.Errorf("the Karmada control plane does not serve %s: apply Kueue's LocalQueue CRD to karmada-apiserver (hack/fleet/setup-multikueue.sh does): %w", obj.GetKind(), err)
					}
					return fmt.Errorf("applying %s %s/%s on Karmada: %w", obj.GetKind(), ns, name, err)
				}
			}
			keep[ns] = true
		}
	}
	// The LocalQueue templates first, then their policies: a policy alone would leave the copies.
	for _, gvk := range []schema.GroupVersionKind{pkgkueue.LocalQueueGVK, pkgkueue.KarmadaPropagationPolicyGVK} {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := k.List(ctx, list, client.MatchingLabels(labels)); err != nil {
			if meta.IsNoMatchError(err) {
				continue
			}
			return fmt.Errorf("listing the tenant's %s templates on Karmada: %w", gvk.Kind, err)
		}
		for i := range list.Items {
			if o := &list.Items[i]; !keep[o.GetNamespace()] {
				if err := k.Delete(ctx, o); client.IgnoreNotFound(err) != nil {
					return fmt.Errorf("withdrawing %s %s/%s from Karmada: %w", gvk.Kind, o.GetNamespace(), o.GetName(), err)
				}
			}
		}
	}
	return nil
}

// labelMultiKueueTenant marks the ManifestWorks carrying a tenant's queues to MultiKueue workers.
const labelMultiKueueTenant = "platform.agentidp.io/multikueue-tenant"

// defaultMultiKueueWorkerQueue is the ClusterQueue a MultiKueue worker runs dispatched builds
// against (the spoke profile's kueue.multiKueueWorker.clusterQueue).
const defaultMultiKueueWorkerQueue = "agentidp-builds"

// multiKueueWorkers are the clusters the MultiKueue admission check's MultiKueueConfig names.
func (r *TenantReconciler) multiKueueWorkers(ctx context.Context) ([]string, error) {
	check := &unstructured.Unstructured{}
	check.SetGroupVersionKind(pkgkueue.AdmissionCheckGVK)
	if err := r.Get(ctx, client.ObjectKey{Name: r.MultiKueueCheck}, check); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	config, _, _ := unstructured.NestedString(check.Object, "spec", "parameters", "name")
	if config == "" {
		return nil, nil
	}
	mk := &unstructured.Unstructured{}
	mk.SetGroupVersionKind(pkgkueue.MultiKueueConfigGVK)
	if err := r.Get(ctx, client.ObjectKey{Name: config}, mk); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	clusters, _, _ := unstructured.NestedStringSlice(mk.Object, "spec", "clusters")
	return clusters, nil
}

// queueNamespaces are where a tenant's LocalQueues go. namespaces: the pipelines namespace, where
// the platform's Argo runs builds, and the namespace of each kubeflow-pipelines or kueue-job
// PipelineClass that exists here (a build's pods carry the tenant's queue). mkNamespaces: those of
// multiKueue kueue-job classes, for the tenant's MultiKueue LocalQueue.
func (r *TenantReconciler) queueNamespaces(ctx context.Context) (namespaces, mkNamespaces []string, err error) {
	namespaces = []string{r.PipelinesNamespace}
	var classes platformv1beta1.PipelineClassList
	if err := r.List(ctx, &classes); err != nil {
		return nil, nil, fmt.Errorf("listing PipelineClasses: %w", err)
	}
	for i := range classes.Items {
		c := &classes.Items[i]
		ns := classQueueNamespace(c)
		if ns == "" {
			continue
		}
		into := &namespaces
		if c.Spec.KueueJob != nil && c.Spec.KueueJob.MultiKueue {
			into = &mkNamespaces
		}
		if slices.Contains(*into, ns) {
			continue
		}
		if err := r.Get(ctx, client.ObjectKey{Name: ns}, &corev1.Namespace{}); err != nil {
			if apierrors.IsNotFound(err) {
				continue // the engine is not installed here yet; its class is not Ready either
			}
			return nil, nil, err
		}
		*into = append(*into, ns)
	}
	return namespaces, mkNamespaces, nil
}

// defaultKubeflowNamespace is where standalone Kubeflow Pipelines runs pods.
const defaultKubeflowNamespace = "kubeflow"

func (r *TenantReconciler) reconcileDelete(ctx context.Context, tenant *platformv1beta1.Tenant) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(tenant, platformv1beta1.Finalizer) {
		return ctrl.Result{}, nil
	}

	if r.LiteLLM != nil {
		if err := r.LiteLLM.DeleteTeam(ctx, litellm.TeamID(tenant.Name)); err != nil {
			return ctrl.Result{}, fmt.Errorf("deleting LiteLLM team: %w", err)
		}
	}
	// Owner references reach no object on the Karmada control plane: withdraw them here.
	if r.MultiKueueCheck != "" {
		k, err := r.Karmada.Client(ctx)
		if err != nil {
			return ctrl.Result{}, err
		}
		if k != nil {
			if err := syncKarmadaWorkerQueues(ctx, k, r.Scheme, tenant.Name, nil, nil, ""); err != nil {
				return ctrl.Result{}, err
			}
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
	b := ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.Tenant{}).
		// A kubeflow-pipelines class added later needs every tenant's LocalQueue in its namespace.
		Watches(&platformv1beta1.PipelineClass{}, handler.EnqueueRequestsFromMapFunc(r.allTenants)).
		Named("tenant")
	if r.MultiKueueCheck != "" {
		// A worker joining or leaving the MultiKueue config gets, or loses, every tenant's queues.
		mk := &unstructured.Unstructured{}
		mk.SetGroupVersionKind(pkgkueue.MultiKueueConfigGVK)
		b = b.Watches(mk, handler.EnqueueRequestsFromMapFunc(r.allTenants))
	}
	if r.KAIParentQueue != "" {
		// A tenant's KAI Queue deleted or edited by hand is put back (only on KAI: elsewhere the kind
		// may not be served).
		q := &unstructured.Unstructured{}
		q.SetGroupVersionKind(kai.QueueGVK)
		b = b.Owns(q)
	}
	return b.Complete(r)
}

// allTenants enqueues every Tenant.
func (r *TenantReconciler) allTenants(ctx context.Context, _ client.Object) []reconcile.Request {
	var tenants platformv1beta1.TenantList
	if err := r.List(ctx, &tenants); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(tenants.Items))
	for _, t := range tenants.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKey{Name: t.Name}})
	}
	return reqs
}
