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
	"errors"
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
	logf "sigs.k8s.io/controller-runtime/pkg/log"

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

	schedule, err := placementSchedule(ctx, r.Client, ma)
	if err != nil {
		reason := "ResidencyUnresolved"
		if errors.Is(err, errInvalidPlacement) {
			reason = "InvalidPlacement"
		}
		return finish(metav1.ConditionFalse, reason, err.Error(), platformv1beta1.PhaseFailed)
	}
	ma.Status.Placement.Jurisdiction = schedule.jurisdiction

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
	backends, err := r.fleetBackends(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	recordOf := map[backendCluster]string{} // backend's cluster -> FleetCluster name
	for i := range members.Items {
		b, c := members.Items[i].Spec.Backend.Name()
		recordOf[backendCluster{b, c}] = members.Items[i].Name
	}
	var current []string
	for _, backend := range backends {
		clusters, err := backend.current(ctx, ma)
		if err != nil {
			return ctrl.Result{}, err
		}
		for _, c := range clusters {
			if name, ok := recordOf[backendCluster{backend.name(), c}]; ok {
				current = append(current, name)
			}
		}
	}

	schedule.currentlyPlaced = current
	decision := scheduleFleet(schedule, members.Items)

	statuses, err := r.deliverPlaced(ctx, ma, backends, members.Items, decision.chosen)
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
	var unheard []string
	for _, s := range statuses {
		allApplied = allApplied && s.Applied
		allReady = allReady && s.Ready == string(metav1.ConditionTrue)
		if s.Ready == string(metav1.ConditionUnknown) {
			unheard = append(unheard, s.Cluster)
		}
	}
	short := ""
	if len(decision.chosen) < schedule.count {
		short = fmt.Sprintf("; only %d of %d clusters are eligible (%s)", len(decision.chosen), schedule.count, decision.message())
	}
	switch {
	case !allApplied:
		return finish(metav1.ConditionUnknown, "Applying", "waiting for work agents to apply the agent"+short, platformv1beta1.PhaseProvisioning)
	case len(unheard) > 0:
		return finish(metav1.ConditionTrue, "Placed", fmt.Sprintf("placed; the hub cannot currently hear from %s, so it is not Ready",
			strings.Join(unheard, ", "))+short, platformv1beta1.PhaseProvisioning)
	case !allReady:
		return finish(metav1.ConditionTrue, "Placed", "placed; waiting for every cluster to report Ready"+short, platformv1beta1.PhaseProvisioning)
	default:
		return finish(metav1.ConditionTrue, "Placed", strings.TrimPrefix(short, "; "), platformv1beta1.PhaseReady)
	}
}

// deliverPlaced hands each backend the chosen FleetClusters it serves (none, for a backend the
// agent should leave) and returns what each reports, by FleetCluster, sorted.
func (r *ManagedAgentReconciler) deliverPlaced(ctx context.Context, ma *platformv1beta1.ManagedAgent, backends []fleetBackend,
	members []platformv1beta1.FleetCluster, chosen []string) ([]platformv1beta1.ClusterPlacementStatus, error) {
	manifests, err := r.placementManifests(ctx, ma)
	if err != nil {
		return nil, err
	}
	recordOf := map[backendCluster]string{}
	operatorOf := map[string]string{}
	byBackend := map[string][]string{}
	for i := range members {
		b, c := members[i].Spec.Backend.Name()
		recordOf[backendCluster{b, c}] = members[i].Name
		operatorOf[members[i].Name] = members[i].Spec.Operator
		if slices.Contains(chosen, members[i].Name) {
			byBackend[b] = append(byBackend[b], c)
		}
	}
	var statuses []platformv1beta1.ClusterPlacementStatus
	judged := map[string]*platformv1beta1.EfficiencyReportStatus{}
	for _, backend := range backends {
		got, err := backend.deliver(ctx, ma, manifests, byBackend[backend.name()])
		if err != nil {
			return nil, err
		}
		for cluster, copy := range got {
			status := copy.status
			status.Cluster, status.Backend = recordOf[backendCluster{backend.name(), cluster}], backend.name()
			status.Operator = operatorOf[status.Cluster]
			statuses = append(statuses, status)
			r.storeMemberUsage(ctx, ma, status.Cluster, status.Operator, copy.usage)
			judged[status.Cluster] = copy.efficiency
		}
	}
	if err := r.storeMemberEfficiency(ctx, ma, judged); err != nil {
		// Placement does not wait on a report.
		logf.FromContext(ctx).Error(err, "Could not store the members' EfficiencyReports")
	}
	slices.SortFunc(statuses, func(a, b platformv1beta1.ClusterPlacementStatus) int { return strings.Compare(a.Cluster, b.Cluster) })
	markUnheard(statuses, members, time.Now())
	return statuses, nil
}

// teardownPlaced withdraws a placed agent from every backend and reports whether it is gone.
func (r *ManagedAgentReconciler) teardownPlaced(ctx context.Context, ma *platformv1beta1.ManagedAgent) (bool, error) {
	backends, err := r.fleetBackends(ctx)
	if err != nil {
		return false, err
	}
	done := true
	for _, backend := range backends {
		gone, err := backend.teardown(ctx, ma)
		if err != nil {
			return false, err
		}
		done = done && gone
	}
	return done, nil
}

// withdrawWork deletes a placed agent's ManifestWork and the cluster's report about it; both share
// the cluster namespace and the work's name. The report's usage is stored first: it is the
// cluster's last word on the agent.
func (r *ManagedAgentReconciler) withdrawWork(ctx context.Context, ma *platformv1beta1.ManagedAgent, work *unstructured.Unstructured) error {
	report := &platformv1beta1.PlacedAgentReport{}
	switch err := r.Get(ctx, client.ObjectKey{Namespace: work.GetNamespace(), Name: work.GetName()}, report); {
	case err == nil:
		if err := r.flushReportUsage(ctx, ma, report); err != nil {
			return err
		}
	case !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err):
		return fmt.Errorf("reading the PlacedAgentReport from cluster %q: %w", work.GetNamespace(), err)
	}
	report = &platformv1beta1.PlacedAgentReport{ObjectMeta: metav1.ObjectMeta{Namespace: work.GetNamespace(), Name: work.GetName()}}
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

// foldReport copies a cluster's PlacedAgentReport onto that cluster's placement status and
// returns the usage it reports. A report filed under the agent's name but naming another agent is
// ignored.
func foldReport(status *platformv1beta1.ClusterPlacementStatus, report *platformv1beta1.PlacedAgentReport,
	ma *platformv1beta1.ManagedAgent) []platformv1beta1.ReportedUsage {
	if report.Spec.AgentNamespace != ma.Namespace || report.Spec.AgentName != ma.Name {
		return nil
	}
	status.Conditions = boundConditions(report.Spec.Conditions)
	status.ObservedGeneration = report.Spec.ObservedGeneration
	status.OperatorVersion = report.Spec.OperatorVersion
	t := report.Spec.ReportTime
	status.LastReportTime = &t
	return boundUsage(report.Spec.Usage)
}

func (r *ManagedAgentReconciler) placedWorks(ctx context.Context, ma *platformv1beta1.ManagedAgent) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(fleet.ManifestWorkGVK.GroupVersion().WithKind("ManifestWorkList"))
	if err := r.List(ctx, list, client.MatchingLabels{platformv1beta1.LabelOwnerUID: string(ma.UID)}); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil // no OCM on this hub
		}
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
// errInvalidPlacement marks a placement whose selector does not parse.
var errInvalidPlacement = errors.New("invalid placement")

// placementSchedule is what the scheduler needs for ma, read from the hub: the jurisdiction its
// residency requires, those its provider policy denies, its tenant's reservation and third-party
// setting, and its selector. Shared by the placer and the admission webhook's preview.
func placementSchedule(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) (fleetSchedule, error) {
	s := fleetSchedule{agentUID: string(ma.UID), count: max(int(ma.Spec.Placement.NumberOfClusters), 1), sandboxClass: ma.Spec.Sandbox.ClassName}
	var err error
	if s.jurisdiction, err = providerrouter.AgentPlacementJurisdiction(ctx, c, ma); err != nil {
		return s, err
	}
	if s.denied, err = providerrouter.AgentDeniedJurisdictions(ctx, c, ma); err != nil {
		return s, err
	}
	if ma.Spec.TenantRef != "" {
		tenant := &platformv1beta1.Tenant{}
		if err := c.Get(ctx, client.ObjectKey{Name: ma.Spec.TenantRef}, tenant); err != nil {
			return s, fmt.Errorf("resolving tenantRef %q: %w", ma.Spec.TenantRef, err)
		}
		if tenant.Spec.IsolationMode == platformv1beta1.IsolationModeCluster {
			s.reservedFor = tenant.Name
		}
		s.allowThirdParty = tenant.Spec.Placement != nil && tenant.Spec.Placement.AllowThirdPartyClusters
	}
	if s.selector, err = placementSelector(ma.Spec.Placement); err != nil {
		return s, fmt.Errorf("%w: %w", errInvalidPlacement, err)
	}
	return s, nil
}

// PlacementPreview says, for an agent being admitted, why no FleetCluster would take it now, or
// "" when at least one would (or the hub cannot tell yet). Admission warns with it and never
// denies: clusters come and go, and the placer keeps trying.
func PlacementPreview(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) string {
	if ma.Spec.Placement == nil {
		return ""
	}
	schedule, err := placementSchedule(ctx, c, ma)
	if err != nil {
		return ""
	}
	var members platformv1beta1.FleetClusterList
	if err := c.List(ctx, &members); err != nil {
		return ""
	}
	decision := scheduleFleet(schedule, members.Items)
	if len(decision.chosen) > 0 {
		return ""
	}
	msg := fmt.Sprintf("no FleetCluster currently qualifies for this placement (of %d recorded)", len(members.Items))
	if why := decision.message(); why != "" {
		msg += ": " + why
	}
	return msg + "; the agent stays unplaced until one does"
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
