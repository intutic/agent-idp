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
