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
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/fleet"
)

// FleetClusterReconciler observes each FleetCluster's backend and reports whether the cluster is
// eligible for placement (Fleet v2 F1, F4). It never writes the backend's record of the cluster: a
// FleetCluster is the hub's, a ManagedCluster is OCM's, a Karmada Cluster is Karmada's.
//
// Backends are read on a timer, not watched: a watch on an OCM or Karmada kind would keep the
// manager from starting on a hub without them (the same reason the placer polls).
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
	// Karmada reaches the Karmada control plane for Karmada FleetClusters (F4); nil when the hub
	// has none.
	Karmada *KarmadaConnection
	// MinOperatorVersion is the oldest member operator new agents are placed with, a semantic
	// version; empty or not semantic, nothing is checked.
	MinOperatorVersion string
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=fleetclusters,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=fleetclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=managedclusters,verbs=get
// +kubebuilder:rbac:groups=addon.open-cluster-management.io,resources=clustermanagementaddons;addontemplates;addondeploymentconfigs;managedclusteraddons,verbs=get;list;watch;create;update;patch;delete

// fleetClusterObservation is what the reconciler found about one FleetCluster.
type fleetClusterObservation struct {
	// available is the backend's view; availableReason and availableMessage explain it.
	available        bool
	availableReason  string
	availableMessage string
	// found: the backend has a cluster of the recorded name, so claims below are meaningful.
	found  bool
	claims map[string]string
	// clusterSet is OCM's ManagedClusterSet membership.
	clusterSet string
	// blockedReason and blockedMessage unready a found, available cluster: a Karmada identity
	// change (frozen) or Push mode (refused).
	blockedReason  string
	blockedMessage string
	// duplicateOf names the older FleetCluster recording the same backend identity, if any.
	duplicateOf string
	tenantFound bool
	// operatorVersion is what the cluster reports its operator to be; minVersion the hub's minimum.
	operatorVersion string
	minVersion      string
	// observed is the backend record's identity; labels and zones what that record says.
	observed platformv1beta1.FleetClusterObserved
	labels   map[string]string
	zones    []string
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
		if fc.Spec.Backend.OCM != nil {
			if err := r.disableReporter(ctx, fc); err != nil {
				return ctrl.Result{}, err
			}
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

	if fc.Spec.Backend.OCM != nil && obs.found && obs.duplicateOf == "" {
		if err := r.enableReporter(ctx, fc); err != nil {
			return ctrl.Result{}, err
		}
	}

	before := fc.Status.DeepCopy()
	wasConsistent := meta.IsStatusConditionTrue(fc.Status.Conditions, platformv1beta1.ConditionConsistent)
	reported, conditions := fleetClusterConditions(fc, obs)
	fc.Status.Reported = reported
	fc.Status.Observed = nil
	if obs.found {
		fc.Status.Observed = &obs.observed
	}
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
	var obs fleetClusterObservation
	var err error
	switch {
	case fc.Spec.Backend.OCM != nil:
		obs, err = r.observeOCM(ctx, fc.Spec.Backend.OCM.ManagedCluster)
	case fc.Spec.Backend.Karmada != nil:
		obs, err = r.observeKarmada(ctx, fc.Spec.Backend.Karmada)
	}
	if err != nil {
		return obs, err
	}
	obs.tenantFound = true
	obs.minVersion = r.MinOperatorVersion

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

func (r *FleetClusterReconciler) observeOCM(ctx context.Context, name string) (fleetClusterObservation, error) {
	mc := &unstructured.Unstructured{}
	mc.SetGroupVersionKind(fleet.ManagedClusterGVK)
	switch err := r.Get(ctx, client.ObjectKey{Name: name}, mc); {
	case meta.IsNoMatchError(err):
		return fleetClusterObservation{availableReason: platformv1beta1.ReasonBackendNotInstalled,
			availableMessage: "Open Cluster Management is not installed on this hub (no ManagedCluster kind)"}, nil
	case apierrors.IsNotFound(err):
		return fleetClusterObservation{availableReason: platformv1beta1.ReasonManagedClusterNotFound,
			availableMessage: fmt.Sprintf("ManagedCluster %s does not exist", name)}, nil
	case err != nil:
		return fleetClusterObservation{}, fmt.Errorf("reading ManagedCluster %s: %w", name, err)
	}
	obs := fleetClusterObservation{found: true, claims: fleet.ManagedClusterClaims(mc), clusterSet: mc.GetLabels()[fleet.ClusterSetLabel]}
	obs.operatorVersion = obs.claims[fleet.OperatorVersionClaim]
	obs.observed = platformv1beta1.FleetClusterObserved{UID: string(mc.GetUID())}
	obs.labels = fleet.ReportedLabels(mc)
	available, msg := fleet.ManagedClusterAvailable(mc)
	obs.available = available
	if available {
		obs.availableReason, obs.availableMessage = platformv1beta1.ReasonManagedClusterReady, fmt.Sprintf("ManagedCluster %s is %s", name, msg)
	} else {
		obs.availableReason, obs.availableMessage = platformv1beta1.ReasonManagedClusterNotReady, fmt.Sprintf("ManagedCluster %s: %s", name, msg)
	}
	return obs, nil
}

func (r *FleetClusterReconciler) observeKarmada(ctx context.Context, rec *platformv1beta1.FleetClusterKarmada) (fleetClusterObservation, error) {
	karmada, err := r.Karmada.Client(ctx)
	if err != nil {
		return fleetClusterObservation{}, err
	}
	if karmada == nil {
		return fleetClusterObservation{availableReason: platformv1beta1.ReasonBackendNotConfigured,
			availableMessage: "this hub has no Karmada control plane configured (fleet.karmada.kubeconfigSecret)"}, nil
	}
	c := &unstructured.Unstructured{}
	c.SetGroupVersionKind(fleet.KarmadaClusterGVK)
	switch err := karmada.Get(ctx, client.ObjectKey{Name: rec.Cluster}, c); {
	case apierrors.IsNotFound(err):
		return fleetClusterObservation{availableReason: platformv1beta1.ReasonKarmadaClusterNotFound,
			availableMessage: fmt.Sprintf("Karmada Cluster %s does not exist", rec.Cluster)}, nil
	case err != nil:
		return fleetClusterObservation{}, fmt.Errorf("reading Karmada Cluster %s: %w", rec.Cluster, err)
	}
	obs := fleetClusterObservation{found: true, claims: fleet.KarmadaClusterReported(c),
		observed: platformv1beta1.FleetClusterObserved{UID: string(c.GetUID()), SyncMode: fleet.KarmadaClusterSyncMode(c)},
		labels:   fleet.ReportedLabels(c), zones: fleet.KarmadaClusterZones(c)}
	if obs.operatorVersion, err = karmadaOperatorVersion(ctx, karmada, rec.Cluster); err != nil {
		return fleetClusterObservation{}, err
	}
	ready, msg := fleet.KarmadaClusterReady(c)
	obs.available = ready
	if ready {
		obs.availableReason, obs.availableMessage = platformv1beta1.ReasonKarmadaClusterReady, fmt.Sprintf("Karmada Cluster %s is Ready", rec.Cluster)
	} else {
		obs.availableReason, obs.availableMessage = platformv1beta1.ReasonKarmadaClusterNotReady, fmt.Sprintf("Karmada Cluster %s: %s", rec.Cluster, msg)
	}
	switch mode := fleet.KarmadaClusterSyncMode(c); {
	case string(c.GetUID()) != rec.UID:
		obs.blockedReason = platformv1beta1.ReasonIdentityChanged
		obs.blockedMessage = fmt.Sprintf("Karmada Cluster %s has uid %s, not the recorded %s: it was deleted and registered again. "+
			"Agents already there stay; nothing new is placed until a fleet admin records the new uid", rec.Cluster, c.GetUID(), rec.UID)
	case mode != fleet.KarmadaSyncModePull:
		obs.blockedReason = platformv1beta1.ReasonPushModeRefused
		obs.blockedMessage = fmt.Sprintf("Karmada Cluster %s is in %s mode, which keeps its credentials on the control plane; only Pull-mode members are accepted", rec.Cluster, mode)
	}
	return obs, nil
}

// karmadaOperatorVersion is the oldest operator version the agents placed on a Karmada member
// report, or "" before any agent is placed there: Karmada has no member-asserted properties to
// carry it otherwise. The operator's Karmada identity may list ResourceBindings everywhere.
func karmadaOperatorVersion(ctx context.Context, karmada client.Client, cluster string) (string, error) {
	bindings := &unstructured.UnstructuredList{}
	bindings.SetGroupVersionKind(fleet.KarmadaResourceBindingGVK)
	if err := karmada.List(ctx, bindings); err != nil {
		return "", fmt.Errorf("listing Karmada ResourceBindings: %w", err)
	}
	oldest := ""
	for i := range bindings.Items {
		if v := fleet.KarmadaReportedOperatorVersion(&bindings.Items[i])[cluster]; v != "" && (oldest == "" || versionLess(v, oldest)) {
			oldest = v
		}
	}
	return oldest, nil
}

// versionLess orders semantic versions; a version that is not one sorts first, so it is the one
// reported.
func versionLess(a, b string) bool {
	va, errA := version.ParseSemantic(a)
	vb, errB := version.ParseSemantic(b)
	switch {
	case errA != nil:
		return true
	case errB != nil:
		return false
	}
	return va.LessThan(vb)
}

// compatibleCondition compares the reported operator version with the minimum.
func compatibleCondition(obs fleetClusterObservation, gen int64) metav1.Condition {
	c := metav1.Condition{Type: platformv1beta1.ConditionCompatible, ObservedGeneration: gen}
	minimum, minErr := version.ParseSemantic(obs.minVersion)
	reported, repErr := version.ParseSemantic(obs.operatorVersion)
	switch {
	case minErr != nil:
		c.Status, c.Reason = metav1.ConditionTrue, platformv1beta1.ReasonNoMinimumVersion
		c.Message = fmt.Sprintf("the hub sets no semantic minimum operator version (%q)", obs.minVersion)
	case obs.operatorVersion == "":
		c.Status, c.Reason = metav1.ConditionUnknown, platformv1beta1.ReasonOperatorVersionUnknown
		c.Message = "the cluster has not reported its operator version"
	case repErr != nil:
		c.Status, c.Reason = metav1.ConditionUnknown, platformv1beta1.ReasonOperatorVersionUnknown
		c.Message = fmt.Sprintf("the cluster reports operator version %q, which is not a semantic version", obs.operatorVersion)
	case reported.LessThan(minimum):
		c.Status, c.Reason = metav1.ConditionFalse, platformv1beta1.ReasonOperatorOutdated
		c.Message = fmt.Sprintf("the cluster runs operator %s, older than the hub's minimum %s: no new agents are placed there", obs.operatorVersion, obs.minVersion)
	default:
		c.Status, c.Reason = metav1.ConditionTrue, platformv1beta1.ReasonOperatorCurrent
		c.Message = fmt.Sprintf("the cluster runs operator %s (minimum %s)", obs.operatorVersion, obs.minVersion)
	}
	return c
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
		ob, oc := other.Spec.Backend.Name()
		if fb, fcl := fc.Spec.Backend.Name(); ob == fb && oc == fcl {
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

// fleetClusterConditions derives the reported properties and the Available, Consistent,
// Compatible and Ready conditions from an observation.
func fleetClusterConditions(fc *platformv1beta1.FleetCluster, obs fleetClusterObservation) (*platformv1beta1.FleetClusterReported, []metav1.Condition) {
	gen := fc.Generation
	cond := func(t string, ok bool, reason, msg string) metav1.Condition {
		s := metav1.ConditionFalse
		if ok {
			s = metav1.ConditionTrue
		}
		return metav1.Condition{Type: t, Status: s, Reason: reason, Message: msg, ObservedGeneration: gen}
	}
	_, name := fc.Spec.Backend.Name()
	available := cond(platformv1beta1.ConditionAvailable, obs.available, obs.availableReason, obs.availableMessage)

	var reported *platformv1beta1.FleetClusterReported
	consistent := cond(platformv1beta1.ConditionConsistent, true, platformv1beta1.ReasonSpokeAgrees,
		"the cluster reports nothing that contradicts this record")
	if obs.found {
		reported = &platformv1beta1.FleetClusterReported{
			Jurisdiction: obs.claims[fleet.JurisdictionClaim],
			Region:       obs.claims[fleet.RegionClaim],
			Tenant:       obs.claims[fleet.TenantClaim],

			OperatorVersion: obs.operatorVersion,
			Labels:          obs.labels,
			Zones:           obs.zones,
		}
		classesClaim, classesClaimed := obs.claims[fleet.SandboxClassesClaim]
		classesComplete := false
		if classesClaimed {
			reported.SandboxClasses, classesComplete = fleet.ParseSandboxClassesClaim(classesClaim)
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
		// Classes asserted here must be Ready there; a cluster may run more than it is asserted to.
		if classesComplete {
			var missing []string
			for _, class := range fc.Spec.SandboxClasses {
				if !slices.Contains(reported.SandboxClasses, class) {
					missing = append(missing, class)
				}
			}
			if len(missing) > 0 {
				diffs = append(diffs, fmt.Sprintf("sandbox classes %v: this record asserts them, and the cluster reports them not Ready", missing))
			}
		}
		for _, k := range slices.Sorted(maps.Keys(fc.Spec.Labels)) {
			if got, ok := obs.labels[k]; ok && got != fc.Spec.Labels[k] {
				diffs = append(diffs, fmt.Sprintf("label %s: the cluster says %q, this record says %q", k, got, fc.Spec.Labels[k]))
			}
		}
		if len(diffs) > 0 {
			consistent = cond(platformv1beta1.ConditionConsistent, false, platformv1beta1.ReasonSpokeDisagrees,
				strings.Join(diffs, "; ")+" (placement follows this record)")
		}
	}

	var ready metav1.Condition
	switch {
	case obs.duplicateOf != "":
		ready = cond(platformv1beta1.ConditionReady, false, platformv1beta1.ReasonDuplicateBackend,
			fmt.Sprintf("FleetCluster %s already records cluster %s", obs.duplicateOf, name))
	case !obs.tenantFound:
		ready = cond(platformv1beta1.ConditionReady, false, platformv1beta1.ReasonTenantNotFound,
			fmt.Sprintf("reserved for Tenant %s, which does not exist", fc.Spec.Tenant))
	case obs.blockedReason != "":
		ready = cond(platformv1beta1.ConditionReady, false, obs.blockedReason, obs.blockedMessage)
	case !obs.available:
		ready = cond(platformv1beta1.ConditionReady, false, obs.availableReason, obs.availableMessage)
	default:
		ready = cond(platformv1beta1.ConditionReady, true, obs.availableReason, "eligible for placement")
	}
	return reported, []metav1.Condition{available, consistent, compatibleCondition(obs, gen), ready}
}

// SetupWithManager registers the reconciler with the manager.
func (r *FleetClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.FleetCluster{}).
		Named("fleetcluster").
		Complete(r)
}
