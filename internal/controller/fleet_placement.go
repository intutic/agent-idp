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
	"time"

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
	"github.com/intutic/agent-idp/pkg/providerrouter"
)

// placements: delete only, to remove the Placements releases before Fleet v2 created.
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=placements,verbs=delete
// +kubebuilder:rbac:groups=work.open-cluster-management.io,resources=manifestworks,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=placedagentreports,verbs=get;list;watch;delete

// placedRequeueInterval is how often a placed agent re-reads decisions and fed-back status.
// OCM's own feedback scrape interval is 30s, so polling faster buys nothing.
const placedRequeueInterval = 30 * time.Second

// reconcilePlaced runs a ManagedAgent with spec.placement as a fleet template: the hub never
// runs the agent itself. The hub's scheduler (scheduleFleet) chooses FleetClusters from the
// tenant's reservation, the jurisdiction its residency requires, its third-party setting and
// the placement's selector; the agent's graph then travels to each chosen cluster as one
// ManifestWork, and each work's fed-back status is folded into status.placement.
//
// Pull-based by design: the hub writes ManifestWorks into each cluster's namespace and the
// spoke's own work agent pulls and applies them, so the hub never holds spoke credentials.
// Secrets are not propagated; a spoke provides credentials itself (e.g. through ESO, M17).
func (r *ManagedAgentReconciler) reconcilePlaced(ctx context.Context, ma *platformv1beta1.ManagedAgent) (ctrl.Result, error) {
	placement := ma.Spec.Placement
	if ma.Status.Placement == nil {
		ma.Status.Placement = &platformv1beta1.PlacementStatus{}
	}
	finish := func(placed metav1.ConditionStatus, reason, message string, phase platformv1beta1.Phase) (ctrl.Result, error) {
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionPlaced, placed, reason, message)
		ready := metav1.ConditionFalse
		if phase == platformv1beta1.PhaseReady {
			ready = metav1.ConditionTrue
		}
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionReady, ready, reason, message)
		ma.Status.Phase = phase
		ma.Status.ObservedGeneration = ma.Generation
		if err := r.Status().Update(ctx, ma); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: placedRequeueInterval}, nil
	}

	jurisdiction, err := providerrouter.AgentPlacementJurisdiction(ctx, r.Client, ma)
	if err != nil {
		return finish(metav1.ConditionFalse, "ResidencyUnresolved", err.Error(), platformv1beta1.PhaseFailed)
	}
	ma.Status.Placement.Jurisdiction = jurisdiction
	tenant, err := r.placementTenant(ctx, ma)
	if err != nil {
		return finish(metav1.ConditionFalse, "ResidencyUnresolved", err.Error(), platformv1beta1.PhaseFailed)
	}
	selector, err := placementSelector(placement)
	if err != nil {
		return finish(metav1.ConditionFalse, "InvalidPlacement", err.Error(), platformv1beta1.PhaseFailed)
	}

	// Placements made before Fleet v2 were OCM Placements owned by the agent; the hub decides now.
	legacy := &unstructured.Unstructured{}
	legacy.SetGroupVersionKind(fleet.PlacementGVK)
	legacy.SetNamespace(ma.Namespace)
	legacy.SetName(fleet.PlacementName(ma.Name))
	if err := r.Delete(ctx, legacy); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return ctrl.Result{}, fmt.Errorf("removing the pre-Fleet-v2 Placement: %w", err)
	}

	var members platformv1beta1.FleetClusterList
	if err := r.List(ctx, &members); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing FleetClusters: %w", err)
	}
	byManagedCluster := map[string]*platformv1beta1.FleetCluster{}
	for i := range members.Items {
		if ocm := members.Items[i].Spec.Backend.OCM; ocm != nil {
			byManagedCluster[ocm.ManagedCluster] = &members.Items[i]
		}
	}
	works, err := r.placedWorks(ctx, ma)
	if err != nil {
		return ctrl.Result{}, err
	}
	var current []string
	for i := range works {
		if fc := byManagedCluster[works[i].GetNamespace()]; fc != nil {
			current = append(current, fc.Name)
		}
	}

	schedule := fleetSchedule{
		agentUID:        string(ma.UID),
		count:           max(int(placement.NumberOfClusters), 1),
		selector:        selector,
		jurisdiction:    jurisdiction,
		currentlyPlaced: current,
	}
	if tenant != nil {
		if tenant.Spec.IsolationMode == platformv1beta1.IsolationModeCluster {
			schedule.reservedFor = tenant.Name
		}
		schedule.allowThirdParty = tenant.Spec.Placement != nil && tenant.Spec.Placement.AllowThirdPartyClusters
	}
	decision := scheduleFleet(schedule, members.Items)

	statuses, err := r.deliverPlaced(ctx, ma, members.Items, decision.chosen)
	if err != nil {
		return ctrl.Result{}, err
	}
	ma.Status.Placement.Clusters = statuses

	if len(decision.chosen) == 0 {
		msg := fmt.Sprintf("no FleetCluster is eligible of %d", len(members.Items))
		if why := decision.message(); why != "" {
			msg += ": " + why
		}
		return finish(metav1.ConditionFalse, "NoMatchingClusters", msg, platformv1beta1.PhasePending)
	}
	allApplied, allReady := len(statuses) == len(decision.chosen), len(statuses) == len(decision.chosen)
	for _, s := range statuses {
		allApplied = allApplied && s.Applied
		allReady = allReady && s.Ready == string(metav1.ConditionTrue)
	}
	short := ""
	if len(decision.chosen) < schedule.count {
		short = fmt.Sprintf("; only %d of %d clusters are eligible (%s)", len(decision.chosen), schedule.count, decision.message())
	}
	switch {
	case !allApplied:
		return finish(metav1.ConditionUnknown, "Applying", "waiting for work agents to apply the agent"+short, platformv1beta1.PhaseProvisioning)
	case !allReady:
		return finish(metav1.ConditionTrue, "Placed", "placed; waiting for every cluster to report Ready"+short, platformv1beta1.PhaseProvisioning)
	default:
		return finish(metav1.ConditionTrue, "Placed", strings.TrimPrefix(short, "; "), platformv1beta1.PhaseReady)
	}
}

// deliverPlaced keeps one ManifestWork carrying ma's graph on each chosen FleetCluster's
// ManagedCluster, withdraws it from every other cluster, and returns what each remaining work
// reports, sorted by cluster.
func (r *ManagedAgentReconciler) deliverPlaced(ctx context.Context, ma *platformv1beta1.ManagedAgent,
	members []platformv1beta1.FleetCluster, chosen []string) ([]platformv1beta1.ClusterPlacementStatus, error) {
	manifests, err := r.placementManifests(ctx, ma)
	if err != nil {
		return nil, err
	}
	agentRef := fleet.AgentRef{Namespace: ma.Namespace, Name: ma.Name}
	workName := fleet.WorkName(ma.Namespace, ma.Name)
	applier := NewApplier(r.Client, r.Scheme)
	chosenBy := map[string]string{} // ManagedCluster name -> FleetCluster name
	for i := range members {
		if slices.Contains(chosen, members[i].Name) {
			chosenBy[members[i].Spec.Backend.OCM.ManagedCluster] = members[i].Name
		}
	}
	for managedCluster := range chosenBy {
		work := fleet.BuildManifestWork(managedCluster, workName, placementWorkLabels(ma), agentRef, manifests)
		if err := applier.Apply(ctx, work, nil); err != nil {
			return nil, fmt.Errorf("applying ManifestWork for cluster %q: %w", managedCluster, err)
		}
	}

	works, err := r.placedWorks(ctx, ma)
	if err != nil {
		return nil, err
	}
	var statuses []platformv1beta1.ClusterPlacementStatus
	for i := range works {
		work := &works[i]
		name, ok := chosenBy[work.GetNamespace()]
		if !ok {
			if err := r.withdrawWork(ctx, work); err != nil {
				return nil, err
			}
			continue
		}
		ws := fleet.ReadWorkStatus(work, agentRef)
		status := platformv1beta1.ClusterPlacementStatus{
			Cluster: name, Backend: "ocm", Applied: ws.Applied, Phase: ws.Phase, Ready: ws.Ready, Endpoint: ws.Endpoint,
		}
		report := &platformv1beta1.PlacedAgentReport{}
		switch err := r.Get(ctx, client.ObjectKey{Namespace: work.GetNamespace(), Name: work.GetName()}, report); {
		case err == nil:
			foldReport(&status, report, ma)
		case !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err):
			return nil, fmt.Errorf("reading the PlacedAgentReport from cluster %q: %w", work.GetNamespace(), err)
		}
		statuses = append(statuses, status)
	}
	slices.SortFunc(statuses, func(a, b platformv1beta1.ClusterPlacementStatus) int { return strings.Compare(a.Cluster, b.Cluster) })
	return statuses, nil
}

// teardownPlaced deletes every ManifestWork of a placed agent and reports whether they are
// gone. Works live in cluster namespaces, so owner references cannot garbage-collect them;
// the Placement itself is owner-referenced and goes with the agent.
func (r *ManagedAgentReconciler) teardownPlaced(ctx context.Context, ma *platformv1beta1.ManagedAgent) (bool, error) {
	works, err := r.placedWorks(ctx, ma)
	if err != nil {
		return false, err
	}
	for i := range works {
		if err := r.withdrawWork(ctx, &works[i]); err != nil {
			return false, err
		}
	}
	return len(works) == 0, nil
}

// withdrawWork deletes a placed agent's ManifestWork and the cluster's report about it; both share
// the cluster namespace and the work's name.
func (r *ManagedAgentReconciler) withdrawWork(ctx context.Context, work *unstructured.Unstructured) error {
	report := &platformv1beta1.PlacedAgentReport{ObjectMeta: metav1.ObjectMeta{Namespace: work.GetNamespace(), Name: work.GetName()}}
	if err := r.Delete(ctx, report); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return fmt.Errorf("deleting the PlacedAgentReport in cluster %q: %w", work.GetNamespace(), err)
	}
	if err := r.Delete(ctx, work); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("withdrawing ManifestWork from cluster %q: %w", work.GetNamespace(), err)
	}
	return nil
}

// reportMessageLimit bounds each reported condition message copied onto the hub agent: a report
// is the member cluster's word, and the hub's status is not its megaphone.
const reportMessageLimit = 1024

// foldReport copies a cluster's PlacedAgentReport onto that cluster's placement status. A report
// filed under the agent's name but naming another agent is ignored.
func foldReport(status *platformv1beta1.ClusterPlacementStatus, report *platformv1beta1.PlacedAgentReport, ma *platformv1beta1.ManagedAgent) {
	if report.Spec.AgentNamespace != ma.Namespace || report.Spec.AgentName != ma.Name {
		return
	}
	conditions := make([]metav1.Condition, 0, len(report.Spec.Conditions))
	for _, c := range report.Spec.Conditions {
		if len(c.Message) > reportMessageLimit {
			c.Message = c.Message[:reportMessageLimit] + "…"
		}
		conditions = append(conditions, c)
	}
	slices.SortFunc(conditions, func(a, b metav1.Condition) int { return strings.Compare(a.Type, b.Type) })
	status.Conditions = conditions
	status.ObservedGeneration = report.Spec.ObservedGeneration
	status.OperatorVersion = report.Spec.OperatorVersion
	t := report.Spec.ReportTime
	status.LastReportTime = &t
}

func (r *ManagedAgentReconciler) placedWorks(ctx context.Context, ma *platformv1beta1.ManagedAgent) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(fleet.ManifestWorkGVK.GroupVersion().WithKind("ManifestWorkList"))
	if err := r.List(ctx, list, client.MatchingLabels{platformv1beta1.LabelOwnerUID: string(ma.UID)}); err != nil {
		return nil, fmt.Errorf("listing ManifestWorks: %w", err)
	}
	return list.Items, nil
}

func placementWorkLabels(ma *platformv1beta1.ManagedAgent) map[string]string {
	return map[string]string{
		platformv1beta1.LabelOwnerKind:      "ManagedAgent",
		platformv1beta1.LabelOwnerNamespace: ma.Namespace,
		platformv1beta1.LabelOwnerName:      ma.Name,
		platformv1beta1.LabelOwnerUID:       string(ma.UID),
	}
}

// placementTenant resolves a placed agent's Tenant; nil when the agent names none.
func (r *ManagedAgentReconciler) placementTenant(ctx context.Context, ma *platformv1beta1.ManagedAgent) (*platformv1beta1.Tenant, error) {
	if ma.Spec.TenantRef == "" {
		return nil, nil
	}
	tenant := &platformv1beta1.Tenant{}
	if err := r.Get(ctx, client.ObjectKey{Name: ma.Spec.TenantRef}, tenant); err != nil {
		return nil, fmt.Errorf("resolving tenantRef %q: %w", ma.Spec.TenantRef, err)
	}
	return tenant, nil
}

// placementManifests is the object graph a placed agent needs on a cluster: its namespace, its
// Tenant, the namespace's Workspace (so a spoke onboards the namespace exactly as the hub did —
// on kagent 1.0 that is what gives the namespace its Substrate WorkerPool and credential-policy
// entry), the agent itself without spec.placement (a spoke runs it locally), and the policies
// and bindings it references. Only platform-owned kinds are carried; referenced Secrets,
// RemoteMCPServers, and MemoryClasses are the spoke's to provide. Status, and metadata other
// than name/namespace/labels, never cross.
func (r *ManagedAgentReconciler) placementManifests(ctx context.Context, ma *platformv1beta1.ManagedAgent) ([]*unstructured.Unstructured, error) {
	out := []*unstructured.Unstructured{{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": ma.Namespace},
	}}}
	add := func(obj client.Object, kind string) error {
		m, err := propagatedManifest(obj, kind)
		if err != nil {
			return err
		}
		out = append(out, m)
		return nil
	}
	getAndAdd := func(name, kind string, obj client.Object) error {
		if name == "" {
			return nil
		}
		key := client.ObjectKey{Namespace: ma.Namespace, Name: name}
		if kind == "Tenant" {
			key.Namespace = ""
		}
		if err := r.Get(ctx, key, obj); err != nil {
			if apierrors.IsNotFound(err) {
				return nil // a dangling reference fails on the spoke exactly as it would here
			}
			return err
		}
		return add(obj, kind)
	}

	if err := getAndAdd(ma.Spec.TenantRef, "Tenant", &platformv1beta1.Tenant{}); err != nil {
		return nil, err
	}
	var workspaces platformv1beta1.WorkspaceList
	if err := r.List(ctx, &workspaces, client.InNamespace(ma.Namespace)); err != nil {
		return nil, err
	}
	for i := range workspaces.Items {
		if err := add(&workspaces.Items[i], "Workspace"); err != nil {
			return nil, err
		}
	}
	spoke := ma.DeepCopy()
	spoke.Spec.Placement = nil
	if spoke.Labels == nil {
		spoke.Labels = map[string]string{}
	}
	spoke.Labels[platformv1beta1.LabelPlacedByHub] = "true" // what the spoke's reporter reports on
	if err := add(spoke, "ManagedAgent"); err != nil {
		return nil, err
	}
	if err := getAndAdd(ma.Spec.Guardrails.PolicyRef, "GuardrailPolicy", &platformv1beta1.GuardrailPolicy{}); err != nil {
		return nil, err
	}
	if ref := ma.Spec.Model.ModelRouteRef; ref != "" {
		mr := &platformv1beta1.ModelRoute{}
		if err := getAndAdd(ref, "ModelRoute", mr); err != nil {
			return nil, err
		}
		if err := getAndAdd(mr.Spec.ProviderPolicyRef, "ProviderPolicy", &platformv1beta1.ProviderPolicy{}); err != nil {
			return nil, err
		}
	}
	for _, t := range ma.Spec.Tools {
		if err := getAndAdd(t.ToolBindingRef, "ToolBinding", &platformv1beta1.ToolBinding{}); err != nil {
			return nil, err
		}
	}
	var memory platformv1beta1.MemoryBindingList
	if err := r.List(ctx, &memory, client.InNamespace(ma.Namespace)); err != nil {
		return nil, err
	}
	for i := range memory.Items {
		if memory.Items[i].Spec.AgentRef == ma.Name {
			if err := add(&memory.Items[i], "MemoryBinding"); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// propagatedManifest renders obj as a clean manifest: apiVersion/kind, name, namespace, the
// user's labels, and spec.
func propagatedManifest(obj client.Object, kind string) (*unstructured.Unstructured, error) {
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, fmt.Errorf("converting %s %s: %w", kind, obj.GetName(), err)
	}
	metadata := map[string]any{"name": obj.GetName()}
	if obj.GetNamespace() != "" {
		metadata["namespace"] = obj.GetNamespace()
	}
	if labels := obj.GetLabels(); len(labels) > 0 {
		copied := map[string]any{}
		for k, v := range labels {
			copied[k] = v
		}
		metadata["labels"] = copied
	}
	m := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": platformv1beta1.GroupVersion.String(), "kind": kind, "metadata": metadata,
	}}
	if spec, ok := content["spec"]; ok {
		m.Object["spec"] = spec
	}
	return m, nil
}

// reconcileDeletePlaced finishes deleting a placed agent once its ManifestWorks are gone —
// deleting a work makes the spoke's work agent remove what it applied, so the agent stops
// running everywhere before the hub object disappears.
func (r *ManagedAgentReconciler) reconcileDeletePlaced(ctx context.Context, ma *platformv1beta1.ManagedAgent) (ctrl.Result, error) {
	done, err := r.teardownPlaced(ctx, ma)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !done {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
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
