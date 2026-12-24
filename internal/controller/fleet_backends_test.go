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
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/fleet"
	pkgkueue "github.com/intutic/agent-idp/pkg/kueue"
)

// fakeKarmada is a Karmada control plane for delivery tests: our platform kinds plus Karmada's
// policies, bindings and interpreter, as karmada-apiserver serves them.
func fakeKarmada(t *testing.T) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := platformv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, meta.RESTScopeRoot)
	for _, kind := range []string{"Tenant"} {
		mapper.Add(platformv1beta1.GroupVersion.WithKind(kind), meta.RESTScopeRoot)
	}
	for _, kind := range []string{"ManagedAgent", "Workspace", "GuardrailPolicy"} {
		mapper.Add(platformv1beta1.GroupVersion.WithKind(kind), meta.RESTScopeNamespace)
	}
	mapper.Add(fleet.KarmadaPropagationPolicyGVK, meta.RESTScopeNamespace)
	mapper.Add(fleet.KarmadaResourceBindingGVK, meta.RESTScopeNamespace)
	mapper.Add(fleet.KarmadaClusterPropagationPolicyGVK, meta.RESTScopeRoot)
	mapper.Add(fleet.KarmadaInterpreterCustomizationGVK, meta.RESTScopeRoot)
	mapper.Add(fleet.KarmadaClusterGVK, meta.RESTScopeRoot)
	mapper.Add(pkgkueue.LocalQueueGVK, meta.RESTScopeNamespace)
	return fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).Build()
}

func manifestOf(t *testing.T, obj client.Object, kind string) *unstructured.Unstructured {
	t.Helper()
	m, err := propagatedManifest(obj, kind)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// A tenant's MultiKueue queues reach Karmada workers as templates and a policy naming exactly them,
// and are withdrawn, templates included, when no worker is left.
func TestSyncKarmadaWorkerQueues(t *testing.T) {
	ctx := context.Background()
	k := fakeKarmada(t)
	lq := func(ns string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(pkgkueue.LocalQueueGVK)
		if err := k.Get(ctx, client.ObjectKey{Namespace: ns, Name: "tenant-acme-mk"}, u); err != nil {
			return nil
		}
		return u
	}
	policy := func(ns string) []string {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(pkgkueue.KarmadaPropagationPolicyGVK)
		if err := k.Get(ctx, client.ObjectKey{Namespace: ns, Name: "tenant-acme-mk"}, u); err != nil {
			return nil
		}
		names, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "placement", "clusterAffinity", "clusterNames")
		return names
	}
	if err := syncKarmadaWorkerQueues(ctx, k, k.Scheme(), "acme", []string{"agentidp-pipelines"}, []string{"eu", "us"}, "agentidp-builds"); err != nil {
		t.Fatal(err)
	}
	if q := lq("agentidp-pipelines"); q == nil {
		t.Fatal("no LocalQueue template")
	} else if cq, _, _ := unstructured.NestedString(q.Object, "spec", "clusterQueue"); cq != "agentidp-builds" {
		t.Errorf("clusterQueue %q", cq)
	}
	if got := policy("agentidp-pipelines"); !slices.Equal(got, []string{"eu", "us"}) {
		t.Errorf("policy clusters %v", got)
	}
	if err := k.Get(ctx, client.ObjectKey{Name: "agentidp-pipelines"}, &corev1.Namespace{}); err != nil {
		t.Errorf("the namespace template: %v", err)
	}
	if err := syncKarmadaWorkerQueues(ctx, k, k.Scheme(), "acme", []string{"agentidp-pipelines"}, nil, "agentidp-builds"); err != nil {
		t.Fatal(err)
	}
	if lq("agentidp-pipelines") != nil || policy("agentidp-pipelines") != nil {
		t.Error("with no Karmada worker left, the template and its policy go")
	}
}

func TestKarmadaDelivery(t *testing.T) {
	ctx := context.Background()
	k := fakeKarmada(t)
	d := karmadaDelivery{r: &ManagedAgentReconciler{Scheme: k.Scheme()}, k: k}
	agentOf := func(name, uid string) (*platformv1beta1.ManagedAgent, []*unstructured.Unstructured) {
		ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name, UID: types.UID(uid)},
			Spec: platformv1beta1.ManagedAgentSpec{TenantRef: "acme"}}
		return ma, []*unstructured.Unstructured{
			{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "team"}}},
			manifestOf(t, &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}, "Tenant"),
			manifestOf(t, &platformv1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "ws"}}, "Workspace"),
			manifestOf(t, ma, "ManagedAgent"),
		}
	}
	tenantClusters := func() []string {
		cpp := &unstructured.Unstructured{}
		cpp.SetGroupVersionKind(fleet.KarmadaClusterPropagationPolicyGVK)
		if err := k.Get(ctx, client.ObjectKey{Name: fleet.TenantPolicyName("acme")}, cpp); err != nil {
			return nil
		}
		names, _, _ := unstructured.NestedStringSlice(cpp.Object, "spec", "placement", "clusterAffinity", "clusterNames")
		return names
	}
	exists := func(obj client.Object) bool {
		err := k.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		return err == nil
	}

	planner, plannerManifests := agentOf("planner", "uid-planner")
	coder, coderManifests := agentOf("coder", "uid-coder")
	if _, err := d.deliver(ctx, planner, plannerManifests, []string{"eu"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.deliver(ctx, coder, coderManifests, []string{"us"}); err != nil {
		t.Fatal(err)
	}

	clusters, err := d.current(ctx, planner)
	if err != nil || !slices.Equal(clusters, []string{"eu"}) {
		t.Errorf("current(planner) = %v, %v; want [eu]", clusters, err)
	}
	template := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "planner"}}
	if !exists(template) || template.Annotations[fleet.DependenciesAnnotation] != "Workspace/ws" {
		t.Errorf("the agent template lists its namespaced dependencies: %v", template.Annotations)
	}
	if got := tenantClusters(); !slices.Equal(got, []string{"eu", "us"}) {
		t.Errorf("the Tenant travels to the union of its agents' clusters: %v", got)
	}

	if _, err := d.teardown(ctx, coder); err != nil {
		t.Fatal(err)
	}
	if got := tenantClusters(); !slices.Equal(got, []string{"eu"}) {
		t.Errorf("after coder leaves, the Tenant stays only where planner runs: %v", got)
	}
	if !exists(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}}) {
		t.Error("planner still runs in the namespace: its template must stay")
	}

	if _, err := d.deliver(ctx, planner, plannerManifests, nil); err != nil {
		t.Fatal(err)
	}
	pp := &unstructured.Unstructured{}
	pp.SetGroupVersionKind(fleet.KarmadaPropagationPolicyGVK)
	pp.SetNamespace("team")
	pp.SetName(fleet.AgentPolicyName("planner"))
	if exists(pp) {
		t.Error("placed on no Karmada cluster, the agent's policy is deleted, never left with an empty list")
	}
	if tenantClusters() != nil || exists(&platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}) {
		t.Error("the last agent of the tenant takes its policy and its Tenant template with it")
	}
	if exists(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}}) {
		t.Error("the last agent of the namespace takes the namespace template, and its shared templates, with it")
	}
}

// recordingBackend is a backend that remembers what it was asked to deliver.
type recordingBackend struct {
	backend string
	got     *[]string
}

func (b recordingBackend) name() string { return b.backend }
func (recordingBackend) current(context.Context, *platformv1beta1.ManagedAgent) ([]string, error) {
	return nil, nil
}
func (b recordingBackend) deliver(_ context.Context, _ *platformv1beta1.ManagedAgent, _ []*unstructured.Unstructured,
	clusters []string) (map[string]placedCopy, error) {
	*b.got = clusters
	out := map[string]placedCopy{}
	for _, c := range clusters {
		out[c] = placedCopy{status: platformv1beta1.ClusterPlacementStatus{Applied: true}}
		if b.backend == "karmada" {
			member := fleet.KarmadaMemberStatus{Applied: true, Status: map[string]any{"reportedEfficiency": map[string]any{"costSource": "None"}}}
			out[c] = memberPlacedCopy(member)
		}
	}
	return out, nil
}
func (recordingBackend) teardown(context.Context, *platformv1beta1.ManagedAgent) (bool, error) {
	return true, nil
}

// TestDeliverPlacedSplitsAcrossBackends: one decision spanning an OCM and a Karmada cluster reaches
// each backend under that backend's own cluster name; a backend with nothing chosen is told to
// withdraw; the statuses come back under the FleetCluster names, with backend and operator.
func TestDeliverPlacedSplitsAcrossBackends(t *testing.T) {
	ctx := context.Background()
	hub := fakeKarmada(t) // any client serving our kinds will do for the manifests
	r := &ManagedAgentReconciler{Client: hub, Scheme: hub.Scheme()}
	ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "planner", UID: "uid-planner"}}
	judgedBy := func() []string {
		var list platformv1beta1.EfficiencyReportList
		if err := hub.List(ctx, &list); err != nil {
			t.Fatal(err)
		}
		out := make([]string, 0, len(list.Items))
		for _, item := range list.Items {
			out = append(out, item.Name+"@"+item.Spec.Cluster)
		}
		return out
	}
	record := func(name string, backend platformv1beta1.FleetClusterBackend, operator string) platformv1beta1.FleetCluster {
		return platformv1beta1.FleetCluster{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: platformv1beta1.FleetClusterSpec{Backend: backend, Operator: operator}}
	}
	members := []platformv1beta1.FleetCluster{
		record("eu", platformv1beta1.FleetClusterBackend{OCM: &platformv1beta1.FleetClusterOCM{ManagedCluster: "mc-eu"}}, "Platform"),
		record("us", platformv1beta1.FleetClusterBackend{OCM: &platformv1beta1.FleetClusterOCM{ManagedCluster: "mc-us"}}, "Platform"),
		record("ch", platformv1beta1.FleetClusterBackend{Karmada: &platformv1beta1.FleetClusterKarmada{Cluster: "k-ch", UID: "u"}}, "ThirdParty"),
	}
	var toOCM, toKarmada, toIdle []string
	backends := []fleetBackend{
		recordingBackend{"ocm", &toOCM}, recordingBackend{"karmada", &toKarmada}, recordingBackend{"idle", &toIdle},
	}

	statuses, err := r.deliverPlaced(ctx, ma, backends, members, []string{"ch", "eu"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(toOCM, []string{"mc-eu"}) || !slices.Equal(toKarmada, []string{"k-ch"}) || toIdle != nil {
		t.Errorf("delivered ocm=%v karmada=%v idle=%v; want [mc-eu] [k-ch] []", toOCM, toKarmada, toIdle)
	}
	got := make([]string, 0, len(statuses))
	for _, s := range statuses {
		got = append(got, s.Cluster+"="+s.Backend+"/"+s.Operator)
	}
	if want := []string{"ch=karmada/ThirdParty", "eu=ocm/Platform"}; !slices.Equal(got, want) {
		t.Errorf("statuses %v; want %v", got, want)
	}
	if reports := judgedBy(); !slices.Equal(reports, []string{"managedagent-planner.ch@ch"}) {
		t.Errorf("reports %v; want the Karmada member's, under its FleetCluster", reports)
	}

	if _, err := r.deliverPlaced(ctx, ma, backends, members, []string{"eu"}); err != nil {
		t.Fatal(err)
	}
	if toKarmada != nil {
		t.Errorf("leaving its only Karmada cluster, the agent is withdrawn there: %v", toKarmada)
	}
	if reports := judgedBy(); len(reports) != 0 {
		t.Errorf("the report of a cluster the agent left stays: %v", reports)
	}
}
