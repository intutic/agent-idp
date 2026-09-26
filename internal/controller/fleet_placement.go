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

// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=placements,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=placementdecisions,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=managedclustersetbindings,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=managedclustersets/bind,verbs=create
// +kubebuilder:rbac:groups=work.open-cluster-management.io,resources=manifestworks,verbs=get;list;watch;create;update;patch;delete

// placedRequeueInterval is how often a placed agent re-reads decisions and fed-back status.
// OCM's own feedback scrape interval is 30s, so polling faster buys nothing.
const placedRequeueInterval = 30 * time.Second

// reconcilePlaced runs a ManagedAgent with spec.placement (M23/D13) as a fleet template: the
// hub never runs the agent itself. It resolves the jurisdiction the tenant's residency demands,
// binds the ClusterSet and applies an OCM Placement requiring that jurisdiction's ClusterClaim,
// then keeps exactly one ManifestWork per decided cluster — carrying the agent and the objects
// it references — and folds each work's fed-back status into status.placement.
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

	// Tenant.spec.isolationMode=cluster: the agent may only go to the tenant's reserved
	// ClusterSet. Admission already denied anything else, so a mismatch here means the Tenant
	// changed after the agent was admitted — surface it, never place around it.
	tenant, err := r.placementTenant(ctx, ma)
	if err != nil {
		return finish(metav1.ConditionFalse, "ResidencyUnresolved", err.Error(), platformv1beta1.PhaseFailed)
	}
	if tenant != nil && tenant.Spec.IsolationMode == platformv1beta1.IsolationModeCluster {
		reserved := ""
		if tenant.Spec.Placement != nil {
			reserved = tenant.Spec.Placement.ClusterSet
		}
		if reserved != placement.ClusterSet {
			return finish(metav1.ConditionFalse, "ReservedClusterSetMismatch",
				fmt.Sprintf("tenant %q is isolated to ClusterSet %q; this agent is placed into %q", tenant.Name, reserved, placement.ClusterSet),
				platformv1beta1.PhaseFailed)
		}
	}

	applier := NewApplier(r.Client, r.Scheme)
	if err := applier.Apply(ctx, fleet.BuildClusterSetBinding(ma.Namespace, placement.ClusterSet), nil); err != nil {
		return finish(metav1.ConditionFalse, "FleetUnavailable", fmt.Sprintf("binding ClusterSet %q: %v", placement.ClusterSet, err), platformv1beta1.PhasePending)
	}
	numberOfClusters := placement.NumberOfClusters
	if numberOfClusters == 0 {
		numberOfClusters = 1
	}
	placementObj := fleet.BuildPlacement(ma.Namespace, fleet.PlacementName(ma.Name), placement.ClusterSet, numberOfClusters,
		claimRequirements(placement, jurisdiction, tenant))
	if err := applier.Apply(ctx, placementObj, ma); err != nil {
		return finish(metav1.ConditionFalse, "FleetUnavailable", fmt.Sprintf("applying Placement: %v", err), platformv1beta1.PhasePending)
	}

	decisions := &unstructured.UnstructuredList{}
	decisions.SetGroupVersionKind(fleet.PlacementDecisionGVK.GroupVersion().WithKind("PlacementDecisionList"))
	if err := r.List(ctx, decisions, client.InNamespace(ma.Namespace),
		client.MatchingLabels{fleet.PlacementLabel: placementObj.GetName()}); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing PlacementDecisions: %w", err)
	}
	clusters := fleet.DecidedClusters(decisions.Items)

	manifests, err := r.placementManifests(ctx, ma)
	if err != nil {
		return ctrl.Result{}, err
	}
	agentRef := fleet.AgentRef{Namespace: ma.Namespace, Name: ma.Name}
	workName := fleet.WorkName(ma.Namespace, ma.Name)
	for _, cluster := range clusters {
		work := fleet.BuildManifestWork(cluster, workName, placementWorkLabels(ma), agentRef, manifests)
		if err := applier.Apply(ctx, work, nil); err != nil {
			return ctrl.Result{}, fmt.Errorf("applying ManifestWork for cluster %q: %w", cluster, err)
		}
	}

	// Withdraw from clusters the Placement no longer selects (a residency or claim change
	// re-places the agent).
	works, err := r.placedWorks(ctx, ma)
	if err != nil {
		return ctrl.Result{}, err
	}
	var statuses []platformv1beta1.ClusterPlacementStatus
	for i := range works {
		work := &works[i]
		if !slices.Contains(clusters, work.GetNamespace()) {
			if err := r.Delete(ctx, work); err != nil && !apierrors.IsNotFound(err) {
				return ctrl.Result{}, fmt.Errorf("withdrawing ManifestWork from cluster %q: %w", work.GetNamespace(), err)
			}
			continue
		}
		ws := fleet.ReadWorkStatus(work, agentRef)
		statuses = append(statuses, platformv1beta1.ClusterPlacementStatus{
			Cluster: work.GetNamespace(), Applied: ws.Applied, Phase: ws.Phase, Ready: ws.Ready, Endpoint: ws.Endpoint,
		})
	}
	slices.SortFunc(statuses, func(a, b platformv1beta1.ClusterPlacementStatus) int { return strings.Compare(a.Cluster, b.Cluster) })
	ma.Status.Placement.Clusters = statuses

	if len(clusters) == 0 {
		msg := "no cluster in ClusterSet " + placement.ClusterSet + " satisfies the placement"
		if jurisdiction != "" {
			msg += fmt.Sprintf(" (jurisdiction %s required by residency)", jurisdiction)
		}
		return finish(metav1.ConditionFalse, "NoMatchingClusters", msg, platformv1beta1.PhasePending)
	}
	allApplied, allReady := len(statuses) == len(clusters), len(statuses) == len(clusters)
	for _, s := range statuses {
		allApplied = allApplied && s.Applied
		allReady = allReady && s.Ready == string(metav1.ConditionTrue)
	}
	switch {
	case !allApplied:
		return finish(metav1.ConditionUnknown, "Applying", "waiting for work agents to apply the agent", platformv1beta1.PhaseProvisioning)
	case !allReady:
		return finish(metav1.ConditionTrue, "Placed", "placed; waiting for every cluster to report Ready", platformv1beta1.PhaseProvisioning)
	default:
		return finish(metav1.ConditionTrue, "Placed", "", platformv1beta1.PhaseReady)
	}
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
		if err := r.Delete(ctx, &works[i]); err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	return len(works) == 0, nil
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

// claimRequirements merges the user's required claims with the two platform-owned ones,
// which always win (the webhook denies a contradicting user claim, so this only matters for
// a Tenant that changed after admission):
//   - the residency-derived jurisdiction, when there is one;
//   - the tenant reservation: a cluster-isolated tenant's agent goes only to clusters
//     claiming that tenant, and every other agent only to clusters claiming no tenant — so a
//     reserved spoke is exclusive in both directions, enforced by the placement engine itself
//     rather than by anything this operator checks after the fact.
func claimRequirements(p *platformv1beta1.PlacementSpec, jurisdiction string, tenant *platformv1beta1.Tenant) []fleet.ClaimRequirement {
	var out []fleet.ClaimRequirement
	for _, c := range p.RequiredClaims {
		if (jurisdiction != "" && c.Name == fleet.JurisdictionClaim) || c.Name == fleet.TenantClaim {
			continue
		}
		out = append(out, fleet.ClaimRequirement{Name: c.Name, Values: c.Values})
	}
	if jurisdiction != "" {
		out = append(out, fleet.ClaimRequirement{Name: fleet.JurisdictionClaim, Values: []string{jurisdiction}})
	}
	if tenant != nil && tenant.Spec.IsolationMode == platformv1beta1.IsolationModeCluster {
		out = append(out, fleet.TenantClaimRequirement(tenant.Name))
	} else {
		out = append(out, fleet.UnreservedClusterRequirement())
	}
	return out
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
