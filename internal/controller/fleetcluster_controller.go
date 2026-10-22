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
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/fleet"
)

// FleetClusterReconciler observes each FleetCluster's backend and reports whether the cluster is
// eligible for placement (Fleet v2 F1). It never writes the backend: a FleetCluster is the hub's
// record of a cluster, and a ManagedCluster is OCM's.
//
// The ManagedCluster is read on a timer, not watched: a watch on an OCM kind would keep the
// manager from starting on a hub with no OCM installed (the same reason the placer polls).
//
// It also enables the status reporter add-on (Fleet v2 F3) on every recorded cluster, so a cluster
// gets a hub identity only once a fleet admin has recorded it.
type FleetClusterReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// SystemNamespace is the namespace the operator runs in, the same on hub and spokes; the
	// reporter add-on installs there. Defaults to agentidp-system.
	SystemNamespace string
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=fleetclusters,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=fleetclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=managedclusters,verbs=get
// +kubebuilder:rbac:groups=addon.open-cluster-management.io,resources=clustermanagementaddons;addontemplates;addondeploymentconfigs;managedclusteraddons,verbs=get;list;watch;create;update;patch;delete

// fleetClusterObservation is what the reconciler found about one FleetCluster.
type fleetClusterObservation struct {
	backendInstalled bool
	found            bool
	available        bool
	availableMessage string
	claims           map[string]string
	clusterSet       string
	// duplicateOf names the older FleetCluster recording the same backend identity, if any.
	duplicateOf string
	tenantFound bool
}

// Reconcile observes one FleetCluster and writes its status.
func (r *FleetClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	fc := &platformv1beta1.FleetCluster{}
	if err := r.Get(ctx, req.NamespacedName, fc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// The finalizer withdraws the reporter add-on, and with it the cluster's hub credential, when
	// the record goes: only recorded clusters may report.
	if !fc.DeletionTimestamp.IsZero() {
		if err := r.disableReporter(ctx, fc); err != nil {
			return ctrl.Result{}, err
		}
		if controllerutil.RemoveFinalizer(fc, platformv1beta1.Finalizer) {
			return ctrl.Result{}, r.Update(ctx, fc)
		}
		return ctrl.Result{}, nil
	}
	if controllerutil.AddFinalizer(fc, platformv1beta1.Finalizer) {
		if err := r.Update(ctx, fc); err != nil {
			return ctrl.Result{}, err
		}
	}
	obs, err := r.observe(ctx, fc)
	if err != nil {
		return ctrl.Result{}, err
	}

	if obs.found && obs.duplicateOf == "" {
		if err := r.enableReporter(ctx, fc); err != nil {
			return ctrl.Result{}, err
		}
	}

	before := fc.Status.DeepCopy()
	wasConsistent := meta.IsStatusConditionTrue(fc.Status.Conditions, platformv1beta1.ConditionConsistent)
	reported, conditions := fleetClusterConditions(fc, obs)
	fc.Status.Reported = reported
	fc.Status.ClusterSet = obs.clusterSet
	fc.Status.ObservedGeneration = fc.Generation
	for _, c := range conditions {
		meta.SetStatusCondition(&fc.Status.Conditions, c)
	}
	if !equality.Semantic.DeepEqual(before, &fc.Status) {
		if err := r.Status().Update(ctx, fc); err != nil {
			return ctrl.Result{}, fmt.Errorf("updating FleetCluster status: %w", err)
		}
		consistent := meta.FindStatusCondition(fc.Status.Conditions, platformv1beta1.ConditionConsistent)
		if r.Recorder != nil && consistent != nil && consistent.Status == metav1.ConditionFalse && (wasConsistent || before.Reported == nil) {
			r.Recorder.Event(fc, corev1.EventTypeWarning, platformv1beta1.ReasonSpokeDisagrees, consistent.Message)
		}
	}
	return ctrl.Result{RequeueAfter: placedRequeueInterval}, nil
}

func (r *FleetClusterReconciler) observe(ctx context.Context, fc *platformv1beta1.FleetCluster) (fleetClusterObservation, error) {
	obs := fleetClusterObservation{tenantFound: true}
	name := fc.Spec.Backend.OCM.ManagedCluster

	mc := &unstructured.Unstructured{}
	mc.SetGroupVersionKind(fleet.ManagedClusterGVK)
	switch err := r.Get(ctx, client.ObjectKey{Name: name}, mc); {
	case meta.IsNoMatchError(err):
	case apierrors.IsNotFound(err):
		obs.backendInstalled = true
	case err != nil:
		return obs, fmt.Errorf("reading ManagedCluster %s: %w", name, err)
	default:
		obs.backendInstalled, obs.found = true, true
		obs.available, obs.availableMessage = fleet.ManagedClusterAvailable(mc)
		obs.claims = fleet.ManagedClusterClaims(mc)
		obs.clusterSet = mc.GetLabels()[fleet.ClusterSetLabel]
	}

	var all platformv1beta1.FleetClusterList
	if err := r.List(ctx, &all); err != nil {
		return obs, fmt.Errorf("listing FleetClusters: %w", err)
	}
	obs.duplicateOf = olderRecordOf(fc, all.Items)

	if fc.Spec.Tenant != "" {
		switch err := r.Get(ctx, client.ObjectKey{Name: fc.Spec.Tenant}, &platformv1beta1.Tenant{}); {
		case apierrors.IsNotFound(err):
			obs.tenantFound = false
		case err != nil:
			return obs, fmt.Errorf("reading Tenant %s: %w", fc.Spec.Tenant, err)
		}
	}
	return obs, nil
}

// enableReporter applies the reporter add-on's hub-wide objects and enables it on fc's cluster,
// owned by fc so deleting the record withdraws it. A hub without OCM's add-on API skips it.
func (r *FleetClusterReconciler) enableReporter(ctx context.Context, fc *platformv1beta1.FleetCluster) error {
	ns := r.SystemNamespace
	if ns == "" {
		ns = defaultSystemNamespace
	}
	applier := NewApplier(r.Client, r.Scheme)
	for _, obj := range fleet.BuildReporterAddon(ns) {
		if err := applier.Apply(ctx, obj, nil); err != nil {
			if meta.IsNoMatchError(err) {
				return nil
			}
			return fmt.Errorf("applying reporter add-on %s: %w", obj.GetKind(), err)
		}
	}
	// No owner reference: OCM's add-on manager makes itself the ManagedClusterAddOn's controller.
	// The FleetCluster's finalizer removes it instead (disableReporter).
	if err := applier.Apply(ctx, fleet.BuildReporterClusterAddon(fc.Spec.Backend.OCM.ManagedCluster), nil); err != nil && !meta.IsNoMatchError(err) {
		return fmt.Errorf("enabling the reporter add-on on %s: %w", fc.Spec.Backend.OCM.ManagedCluster, err)
	}
	return nil
}

// disableReporter removes the reporter add-on from fc's cluster, unless an older record of the
// same cluster still stands.
func (r *FleetClusterReconciler) disableReporter(ctx context.Context, fc *platformv1beta1.FleetCluster) error {
	var all platformv1beta1.FleetClusterList
	if err := r.List(ctx, &all); err != nil {
		return fmt.Errorf("listing FleetClusters: %w", err)
	}
	for i := range all.Items {
		other := &all.Items[i]
		if other.Name != fc.Name && other.DeletionTimestamp.IsZero() && other.Spec.Backend.OCM != nil &&
			other.Spec.Backend.OCM.ManagedCluster == fc.Spec.Backend.OCM.ManagedCluster {
			return nil
		}
	}
	mca := fleet.BuildReporterClusterAddon(fc.Spec.Backend.OCM.ManagedCluster)
	if err := r.Delete(ctx, mca); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return fmt.Errorf("disabling the reporter add-on on %s: %w", fc.Spec.Backend.OCM.ManagedCluster, err)
	}
	return nil
}

// olderRecordOf returns the name of the FleetCluster that records the same backend identity as
// fc and was created first (by creation time, then name), or "" when fc is that record. Only one
// record per cluster may be Ready, or two jurisdictions could be asserted for one cluster.
func olderRecordOf(fc *platformv1beta1.FleetCluster, all []platformv1beta1.FleetCluster) string {
	var same []platformv1beta1.FleetCluster
	for _, other := range all {
		if other.Spec.Backend.OCM != nil && other.Spec.Backend.OCM.ManagedCluster == fc.Spec.Backend.OCM.ManagedCluster {
			same = append(same, other)
		}
	}
	slices.SortFunc(same, func(a, b platformv1beta1.FleetCluster) int {
		if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	if len(same) == 0 || same[0].Name == fc.Name {
		return ""
	}
	return same[0].Name
}

// fleetClusterConditions derives the reported properties and the Available, Consistent and Ready
// conditions from an observation.
func fleetClusterConditions(fc *platformv1beta1.FleetCluster, obs fleetClusterObservation) (*platformv1beta1.FleetClusterReported, []metav1.Condition) {
	gen := fc.Generation
	cond := func(t string, ok bool, reason, msg string) metav1.Condition {
		s := metav1.ConditionFalse
		if ok {
			s = metav1.ConditionTrue
		}
		return metav1.Condition{Type: t, Status: s, Reason: reason, Message: msg, ObservedGeneration: gen}
	}
	name := fc.Spec.Backend.OCM.ManagedCluster

	var available metav1.Condition
	switch {
	case !obs.backendInstalled:
		available = cond(platformv1beta1.ConditionAvailable, false, platformv1beta1.ReasonBackendNotInstalled,
			"Open Cluster Management is not installed on this hub (no ManagedCluster kind)")
	case !obs.found:
		available = cond(platformv1beta1.ConditionAvailable, false, platformv1beta1.ReasonManagedClusterNotFound,
			fmt.Sprintf("ManagedCluster %s does not exist", name))
	case !obs.available:
		available = cond(platformv1beta1.ConditionAvailable, false, platformv1beta1.ReasonManagedClusterNotReady,
			fmt.Sprintf("ManagedCluster %s: %s", name, obs.availableMessage))
	default:
		available = cond(platformv1beta1.ConditionAvailable, true, platformv1beta1.ReasonManagedClusterReady,
			fmt.Sprintf("ManagedCluster %s is %s", name, obs.availableMessage))
	}

	var reported *platformv1beta1.FleetClusterReported
	consistent := cond(platformv1beta1.ConditionConsistent, true, platformv1beta1.ReasonSpokeAgrees,
		"the cluster reports nothing that contradicts this record")
	if obs.found {
		reported = &platformv1beta1.FleetClusterReported{
			Jurisdiction: obs.claims[fleet.JurisdictionClaim],
			Region:       obs.claims[fleet.RegionClaim],
			Tenant:       obs.claims[fleet.TenantClaim],
		}
		// A claim the cluster does not make is no disagreement; one it makes must match. A tenant
		// claim on a cluster this record does not reserve is a disagreement too.
		var diffs []string
		differs := func(field, claim, want string, fold bool) {
			got, made := obs.claims[claim]
			switch {
			case !made:
			case fold && strings.EqualFold(got, want), !fold && got == want:
			default:
				diffs = append(diffs, fmt.Sprintf("%s: the cluster claims %q, this record says %q", field, got, want))
			}
		}
		differs("jurisdiction", fleet.JurisdictionClaim, fc.Spec.Jurisdiction, true)
		differs("region", fleet.RegionClaim, fc.Spec.Region, true)
		differs("tenant", fleet.TenantClaim, fc.Spec.Tenant, false)
		if len(diffs) > 0 {
			consistent = cond(platformv1beta1.ConditionConsistent, false, platformv1beta1.ReasonSpokeDisagrees,
				strings.Join(diffs, "; ")+" (placement follows this record)")
		}
	}

	var ready metav1.Condition
	switch {
	case obs.duplicateOf != "":
		ready = cond(platformv1beta1.ConditionReady, false, platformv1beta1.ReasonDuplicateBackend,
			fmt.Sprintf("FleetCluster %s already records ManagedCluster %s", obs.duplicateOf, name))
	case !obs.tenantFound:
		ready = cond(platformv1beta1.ConditionReady, false, platformv1beta1.ReasonTenantNotFound,
			fmt.Sprintf("reserved for Tenant %s, which does not exist", fc.Spec.Tenant))
	case available.Status != metav1.ConditionTrue:
		ready = cond(platformv1beta1.ConditionReady, false, available.Reason, available.Message)
	default:
		ready = cond(platformv1beta1.ConditionReady, true, platformv1beta1.ReasonManagedClusterReady, "eligible for placement")
	}
	return reported, []metav1.Condition{available, consistent, ready}
}

// SetupWithManager registers the reconciler with the manager.
func (r *FleetClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.FleetCluster{}).
		Named("fleetcluster").
		Complete(r)
}
