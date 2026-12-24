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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/fleet"
)

// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// A fleet backend delivers a placed agent to the member clusters the hub's scheduler chose for
// it (Fleet v2 F4). It knows clusters by its own names; the placer maps them to FleetClusters.
type fleetBackend interface {
	name() string
	// current lists the clusters the agent is delivered to now.
	current(ctx context.Context, ma *platformv1beta1.ManagedAgent) ([]string, error)
	// deliver puts the agent's manifests on exactly clusters (none: withdraw it everywhere) and
	// returns what each one reports, its status's Cluster and Backend left for the placer.
	deliver(ctx context.Context, ma *platformv1beta1.ManagedAgent, manifests []*unstructured.Unstructured,
		clusters []string) (map[string]placedCopy, error)
	// teardown withdraws the agent everywhere and reports whether it is gone.
	teardown(ctx context.Context, ma *platformv1beta1.ManagedAgent) (bool, error)
}

// placedCopy is what one cluster reports of its copy of an agent: its status, the usage it metered
// there and, from Karmada, how it judged the agent's size (OCM members write that to the hub).
type placedCopy struct {
	status     platformv1beta1.ClusterPlacementStatus
	usage      []platformv1beta1.ReportedUsage
	efficiency *platformv1beta1.EfficiencyReportStatus
}

// backendCluster is a cluster as its backend names it.
type backendCluster struct{ backend, cluster string }

// fleetBackends are the backends this hub has: OCM always (it is a no-op without OCM), Karmada
// when a control plane is configured.
func (r *ManagedAgentReconciler) fleetBackends(ctx context.Context) ([]fleetBackend, error) {
	backends := []fleetBackend{ocmDelivery{r}}
	karmada, err := r.Karmada.Client(ctx)
	if err != nil {
		return nil, err
	}
	if karmada != nil {
		backends = append(backends, karmadaDelivery{r: r, k: karmada})
	}
	return backends, nil
}

// ocmDelivery carries an agent's graph to each cluster as one ManifestWork in the cluster's
// namespace; each spoke's work agent pulls and applies it.
type ocmDelivery struct{ r *ManagedAgentReconciler }

func (ocmDelivery) name() string { return "ocm" }

func (o ocmDelivery) current(ctx context.Context, ma *platformv1beta1.ManagedAgent) ([]string, error) {
	works, err := o.r.placedWorks(ctx, ma)
	clusters := make([]string, 0, len(works))
	for i := range works {
		clusters = append(clusters, works[i].GetNamespace())
	}
	return clusters, err
}

func (o ocmDelivery) deliver(ctx context.Context, ma *platformv1beta1.ManagedAgent, manifests []*unstructured.Unstructured,
	clusters []string) (map[string]placedCopy, error) {
	agentRef := fleet.AgentRef{Namespace: ma.Namespace, Name: ma.Name}
	workName := fleet.WorkName(ma.Namespace, ma.Name)
	applier := NewApplier(o.r.Client, o.r.Scheme)
	for _, cluster := range clusters {
		work := fleet.BuildManifestWork(cluster, workName, placementWorkLabels(ma), agentRef, manifests)
		if err := applier.Apply(ctx, work, nil); err != nil {
			return nil, fmt.Errorf("applying ManifestWork for cluster %q: %w", cluster, err)
		}
	}
	works, err := o.r.placedWorks(ctx, ma)
	if err != nil {
		return nil, err
	}
	out := map[string]placedCopy{}
	for i := range works {
		work := &works[i]
		if !slices.Contains(clusters, work.GetNamespace()) {
			if err := o.r.withdrawWork(ctx, ma, work); err != nil {
				return nil, err
			}
			continue
		}
		ws := fleet.ReadWorkStatus(work, agentRef)
		copy := placedCopy{status: platformv1beta1.ClusterPlacementStatus{Applied: ws.Applied, Phase: ws.Phase, Ready: ws.Ready, Endpoint: ws.Endpoint}}
		report := &platformv1beta1.PlacedAgentReport{}
		switch err := o.r.Get(ctx, client.ObjectKey{Namespace: work.GetNamespace(), Name: work.GetName()}, report); {
		case err == nil:
			copy.usage = foldReport(&copy.status, report, ma)
		case !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err):
			return nil, fmt.Errorf("reading the PlacedAgentReport from cluster %q: %w", work.GetNamespace(), err)
		}
		out[work.GetNamespace()] = copy
	}
	return out, nil
}

func (o ocmDelivery) teardown(ctx context.Context, ma *platformv1beta1.ManagedAgent) (bool, error) {
	works, err := o.r.placedWorks(ctx, ma)
	if err != nil {
		return false, err
	}
	for i := range works {
		if err := o.r.withdrawWork(ctx, ma, &works[i]); err != nil {
			return false, err
		}
	}
	return len(works) == 0, nil
}

// karmadaDelivery writes the agent's graph to the Karmada control plane as resource templates and
// names the chosen clusters in a PropagationPolicy; Karmada syncs them. See pkg/fleet/karmada.go
// for how dependencies and the cluster-scoped Tenant travel.
type karmadaDelivery struct {
	r *ManagedAgentReconciler
	k client.Client
}

func (karmadaDelivery) name() string { return "karmada" }

func (d karmadaDelivery) current(ctx context.Context, ma *platformv1beta1.ManagedAgent) ([]string, error) {
	pp := &unstructured.Unstructured{}
	pp.SetGroupVersionKind(fleet.KarmadaPropagationPolicyGVK)
	if err := d.k.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: fleet.AgentPolicyName(ma.Name)}, pp); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	names, _, _ := unstructured.NestedStringSlice(pp.Object, "spec", "placement", "clusterAffinity", "clusterNames")
	return names, nil
}

func (d karmadaDelivery) deliver(ctx context.Context, ma *platformv1beta1.ManagedAgent, manifests []*unstructured.Unstructured,
	clusters []string) (map[string]placedCopy, error) {
	if len(clusters) == 0 {
		if _, err := d.teardown(ctx, ma); err != nil {
			return nil, err
		}
		return nil, nil
	}
	applier := NewApplier(d.k, d.r.Scheme)
	if err := applier.Apply(ctx, fleet.BuildManagedAgentInterpreter(), nil); err != nil {
		return nil, fmt.Errorf("applying the Karmada interpreter for ManagedAgent: %w", err)
	}
	// Templates: the agent's dependencies first, so its propagation never runs ahead of them.
	var deps []string
	var agent *unstructured.Unstructured
	for _, m := range manifests {
		m = m.DeepCopy()
		switch {
		case m.GetKind() == "ManagedAgent":
			agent = m
			continue
		case m.GetNamespace() != "":
			deps = append(deps, m.GetKind()+"/"+m.GetName())
		}
		if err := applier.Apply(ctx, m, nil); err != nil {
			return nil, fmt.Errorf("applying the Karmada template %s %s: %w", m.GetKind(), m.GetName(), err)
		}
	}
	if agent == nil {
		return nil, fmt.Errorf("no ManagedAgent among the placement manifests of %s/%s", ma.Namespace, ma.Name)
	}
	annotations := agent.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[fleet.DependenciesAnnotation] = fleet.DependenciesValue(deps)
	agent.SetAnnotations(annotations)
	if err := applier.Apply(ctx, agent, nil); err != nil {
		return nil, fmt.Errorf("applying the Karmada template for the agent: %w", err)
	}
	if err := d.setTenantShare(ctx, ma, clusters); err != nil {
		return nil, err
	}
	pp, err := fleet.BuildAgentPropagationPolicy(ma.Namespace, ma.Name, clusters, placementWorkLabels(ma))
	if err != nil {
		return nil, err
	}
	if err := applier.Apply(ctx, pp, nil); err != nil {
		return nil, fmt.Errorf("applying the agent's PropagationPolicy: %w", err)
	}

	binding := &unstructured.Unstructured{}
	binding.SetGroupVersionKind(fleet.KarmadaResourceBindingGVK)
	members := map[string]fleet.KarmadaMemberStatus{}
	switch err := d.k.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: fleet.AgentBindingName(ma.Name)}, binding); {
	case err == nil:
		members = fleet.ReadBindingStatus(binding)
	case !apierrors.IsNotFound(err):
		return nil, fmt.Errorf("reading the agent's ResourceBinding: %w", err)
	}
	out := make(map[string]placedCopy, len(clusters))
	for _, cluster := range clusters {
		out[cluster] = memberPlacedCopy(members[cluster])
	}
	return out, nil
}

// memberPlacedCopy reads one member's copy of the agent, as Karmada reflected its whole status.
// Like a PlacedAgentReport it is the member's word, bounded the same way.
func memberPlacedCopy(member fleet.KarmadaMemberStatus) placedCopy {
	status := platformv1beta1.ClusterPlacementStatus{Applied: member.Applied}
	if member.Status == nil {
		return placedCopy{status: status}
	}
	var spoke platformv1beta1.ManagedAgentStatus
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(member.Status, &spoke); err != nil {
		return placedCopy{status: status}
	}
	status.Phase = string(spoke.Phase)
	status.Endpoint = spoke.Endpoint
	status.ObservedGeneration = spoke.ObservedGeneration
	status.OperatorVersion = spoke.OperatorVersion
	status.Conditions = boundConditions(spoke.Conditions)
	if ready := meta.FindStatusCondition(spoke.Conditions, platformv1beta1.ConditionReady); ready != nil {
		status.Ready = string(ready.Status)
	}
	return placedCopy{status: status, usage: boundUsage(spoke.ReportedUsage), efficiency: spoke.ReportedEfficiency}
}

// setTenantShare records this agent's clusters on its tenant's ClusterPropagationPolicy, so the
// Tenant object travels to the union of every agent's clusters. Optimistic concurrency keeps two
// agents from dropping each other's share; a conflict is returned and retried.
func (d karmadaDelivery) setTenantShare(ctx context.Context, ma *platformv1beta1.ManagedAgent, clusters []string) error {
	if ma.Spec.TenantRef == "" {
		return nil
	}
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(fleet.KarmadaClusterPropagationPolicyGVK)
	err := d.k.Get(ctx, client.ObjectKey{Name: fleet.TenantPolicyName(ma.Spec.TenantRef)}, policy)
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("reading the tenant's ClusterPropagationPolicy: %w", err)
	}
	if !fleet.SetTenantShare(policy, ma.Spec.TenantRef, string(ma.UID), clusters) {
		// The last agent of the tenant is gone. Karmada keeps what a deleted policy propagated, so
		// the Tenant template goes too, and with it every member's copy.
		if exists {
			if err := d.k.Delete(ctx, policy); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("deleting the tenant's ClusterPropagationPolicy: %w", err)
			}
		}
		tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: ma.Spec.TenantRef}}
		if err := d.k.Delete(ctx, tenant); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("withdrawing the Tenant template from Karmada: %w", err)
		}
		return nil
	}
	if exists {
		err = d.k.Update(ctx, policy)
	} else {
		err = d.k.Create(ctx, policy)
	}
	if err != nil {
		return fmt.Errorf("recording the agent's share of the tenant's ClusterPropagationPolicy: %w", err)
	}
	return nil
}

// teardown deletes the agent's PropagationPolicy and template, and its tenant share. Karmada
// removes the agent from every member, and the dependencies no other agent needs; the agent is
// gone when its ResourceBinding is. The last agent out of a namespace or tenant also deletes the
// namespace or Tenant template, since Karmada keeps what a deleted policy propagated.
func (d karmadaDelivery) teardown(ctx context.Context, ma *platformv1beta1.ManagedAgent) (bool, error) {
	for _, obj := range []*unstructured.Unstructured{
		{Object: map[string]any{"apiVersion": fleet.KarmadaPropagationPolicyGVK.GroupVersion().String(), "kind": fleet.KarmadaPropagationPolicyGVK.Kind}},
		{Object: map[string]any{"apiVersion": platformv1beta1.GroupVersion.String(), "kind": "ManagedAgent"}},
	} {
		name := ma.Name
		if obj.GetKind() == fleet.KarmadaPropagationPolicyGVK.Kind {
			name = fleet.AgentPolicyName(ma.Name)
		}
		obj.SetNamespace(ma.Namespace)
		obj.SetName(name)
		if err := d.k.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return false, fmt.Errorf("withdrawing %s %s from Karmada: %w", obj.GetKind(), name, err)
		}
	}
	if err := d.setTenantShare(ctx, ma, nil); err != nil {
		return false, err
	}
	// The last placed agent of a namespace takes the namespace template with it, and so every
	// shared template in it (Workspace, GuardrailPolicy, ...): Karmada would otherwise keep them,
	// and the namespace, on every member.
	var agents platformv1beta1.ManagedAgentList
	if err := d.k.List(ctx, &agents, client.InNamespace(ma.Namespace)); err != nil && !meta.IsNoMatchError(err) {
		return false, fmt.Errorf("listing the namespace's agent templates on Karmada: %w", err)
	}
	if len(agents.Items) == 0 {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ma.Namespace}}
		if err := d.k.Delete(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("withdrawing namespace %s from Karmada: %w", ma.Namespace, err)
		}
	}
	binding := &unstructured.Unstructured{}
	binding.SetGroupVersionKind(fleet.KarmadaResourceBindingGVK)
	err := d.k.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: fleet.AgentBindingName(ma.Name)}, binding)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return true, nil
	}
	return false, client.IgnoreNotFound(err)
}

// reportBytesLimit bounds what one cluster's conditions may add to the hub agent's status.
const reportBytesLimit = 16 << 10

// boundConditions copies a member's conditions, sorted: at most 32, messages cut to
// reportMessageLimit, and no more than reportBytesLimit in all.
func boundConditions(in []metav1.Condition) []metav1.Condition {
	if len(in) > 32 {
		in = in[:32]
	}
	out := make([]metav1.Condition, 0, len(in))
	size := 0
	for _, c := range in {
		if len(c.Message) > reportMessageLimit {
			c.Message = c.Message[:reportMessageLimit] + "…"
		}
		if size += len(c.Type) + len(c.Reason) + len(c.Message) + 64; size > reportBytesLimit {
			break
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b metav1.Condition) int { return strings.Compare(a.Type, b.Type) })
	return out
}

// reportStaleAfter is how long a cluster may go without reporting an agent before the hub stops
// presenting what it last said as current: three missed re-reports (reportInterval).
const reportStaleAfter = 3 * reportInterval

// Reasons the hub shows, in place of a cluster's own, on the conditions it can no longer vouch for.
const (
	reasonClusterUnavailable = "ClusterUnavailable"
	reasonReportStale        = "ReportStale"
)

// markUnheard turns each cluster's reported conditions, and its ready, to Unknown when the hub
// cannot currently hear from that cluster: its FleetCluster is not Available, or (OCM) its last
// report is older than reportStaleAfter. The last reported status and reason stay in the message,
// and the agent is not Ready while any of its clusters is unheard.
func markUnheard(statuses []platformv1beta1.ClusterPlacementStatus, members []platformv1beta1.FleetCluster, now time.Time) {
	for i := range statuses {
		s := &statuses[i]
		var reason, why string
		// Only an observed unavailability counts: a record not yet observed has no Available.
		var availability *metav1.Condition
		if fc := memberNamed(members, s.Cluster); fc != nil {
			availability = meta.FindStatusCondition(fc.Status.Conditions, platformv1beta1.ConditionAvailable)
		}
		switch {
		case availability != nil && availability.Status != metav1.ConditionTrue:
			reason, why = reasonClusterUnavailable, "the cluster is not available"
		case s.LastReportTime != nil && now.Sub(s.LastReportTime.Time) > reportStaleAfter:
			reason, why = reasonReportStale, "no report since "+s.LastReportTime.UTC().Format(time.RFC3339)
		default:
			continue
		}
		s.Ready = string(metav1.ConditionUnknown)
		for j := range s.Conditions {
			c := &s.Conditions[j]
			if c.Status == metav1.ConditionUnknown && (c.Reason == reasonClusterUnavailable || c.Reason == reasonReportStale) {
				continue
			}
			c.Message = fmt.Sprintf("%s; last reported %s/%s: %s", why, c.Status, c.Reason, c.Message)
			if len(c.Message) > reportMessageLimit {
				c.Message = c.Message[:reportMessageLimit] + "…"
			}
			c.Status, c.Reason = metav1.ConditionUnknown, reason
		}
	}
}

func memberNamed(members []platformv1beta1.FleetCluster, name string) *platformv1beta1.FleetCluster {
	for i := range members {
		if members[i].Name == name {
			return &members[i]
		}
	}
	return nil
}
