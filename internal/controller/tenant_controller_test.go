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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	pkgkueue "github.com/ishangupta-ds/agent-idp/pkg/kueue"
	"github.com/ishangupta-ds/agent-idp/pkg/litellm"
)

// fakeLiteLLMTeamServer is a minimal in-memory stand-in for LiteLLM's team management API,
// enough to exercise TenantReconciler's EnsureTeam/DeleteTeam calls without a live proxy.
// pkg/litellm's own tests cover the client's request/response handling in detail; this
// fake only needs to be consistent enough for the reconciler-level behavior under test.
func fakeLiteLLMTeamServer() (*httptest.Server, *[]string) {
	var created []string
	mux := http.NewServeMux()
	mux.HandleFunc("/team/info", func(w http.ResponseWriter, r *http.Request) {
		teamID := r.URL.Query().Get("team_id")
		if slices.Contains(created, teamID) {
			_ = json.NewEncoder(w).Encode(map[string]any{"team_info": litellm.Team{TeamID: teamID}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "404"}})
	})
	mux.HandleFunc("/team/new", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			TeamID string `json:"team_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		created = append(created, req.TeamID)
		_ = json.NewEncoder(w).Encode(litellm.Team{TeamID: req.TeamID})
	})
	mux.HandleFunc("/team/delete", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"deleted_teams": []string{}})
	})
	srv := httptest.NewServer(mux)
	return srv, &created
}

var _ = Describe("TenantReconciler", func() {
	It("adds the finalizer on first reconcile without touching LiteLLM (no client configured)", func() {
		name := "tenant-nolitellm-" + randSuffix()
		tenant := &platformv1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: name}}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })

		r := &TenantReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		key := types.NamespacedName{Name: name}

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &platformv1alpha1.Tenant{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Finalizers).To(ContainElement(platformv1alpha1.Finalizer))
	})

	It("creates a matching LiteLLM team from quotas and removes it on deletion", func() {
		srv, created := fakeLiteLLMTeamServer()
		defer srv.Close()

		name := "tenant-acme-" + randSuffix()
		budget := resource.MustParse("100")
		tenant := &platformv1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       platformv1alpha1.TenantSpec{Quotas: platformv1alpha1.TenantQuotas{MaxUSDPerDay: &budget}},
		}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())

		r := &TenantReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), LiteLLM: litellm.NewClient(srv.URL, "sk-test", nil)}
		key := types.NamespacedName{Name: name}

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}) // adds finalizer
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key}) // syncs the team
		Expect(err).NotTo(HaveOccurred())

		Expect(*created).To(ContainElement(litellm.TeamID(name)))

		got := &platformv1alpha1.Tenant{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		found := false
		for _, c := range got.Status.Conditions {
			if c.Type == conditionLiteLLMTeamReady {
				found = true
				Expect(c.Status).To(Equal(metav1.ConditionTrue))
			}
		}
		Expect(found).To(BeTrue(), "expected a LiteLLMTeamReady condition")

		By("deleting the tenant removes the finalizer (team deletion is exercised via a live cluster e2e)")
		Expect(k8sClient.Delete(ctx, tenant)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, &platformv1alpha1.Tenant{})).NotTo(Succeed())
	})
})

var _ = Describe("TenantReconciler Kueue queue sync (M12e)", func() {
	It("creates a per-tenant ClusterQueue/LocalQueue pair with the real MaxGPUs quota, independent of LiteLLM", func() {
		// LocalQueue is namespaced — Kueue (and the API server) requires its target
		// namespace to already exist; unlike ClusterQueue's cluster scope, there's no
		// implicit creation here.
		pipelinesNS := "agentidp-pipelines-test-" + randSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: pipelinesNS}})).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: pipelinesNS}}) })

		name := "tenant-kueue-" + randSuffix()
		tenant := &platformv1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       platformv1alpha1.TenantSpec{Quotas: platformv1alpha1.TenantQuotas{MaxGPUs: 3}},
		}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })

		r := &TenantReconciler{
			Client:             k8sClient,
			Scheme:             k8sClient.Scheme(),
			Applier:            NewApplier(k8sClient, k8sClient.Scheme()),
			KueueEnabled:       true,
			KueueFlavorName:    "test-flavor",
			PipelinesNamespace: pipelinesNS,
			// LiteLLM deliberately left nil — Kueue sync must not depend on it.
		}
		key := types.NamespacedName{Name: name}

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}) // adds finalizer
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key}) // syncs queues
		Expect(err).NotTo(HaveOccurred())

		cq := &unstructured.Unstructured{}
		cq.SetGroupVersionKind(pkgkueue.ClusterQueueGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: pkgkueue.QueueName(name)}, cq)).To(Succeed())
		resources, found, err := unstructured.NestedSlice(cq.Object, "spec", "resourceGroups")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		group, _ := resources[0].(map[string]any)
		flavors, _ := group["flavors"].([]any)
		flavor, _ := flavors[0].(map[string]any)
		Expect(flavor["name"]).To(Equal("test-flavor"))
		quotaResources, _ := flavor["resources"].([]any)
		var gotGPUQuota any
		for _, res := range quotaResources {
			entry, _ := res.(map[string]any)
			if entry["name"] == "nvidia.com/gpu" {
				gotGPUQuota = entry["nominalQuota"]
			}
		}
		Expect(gotGPUQuota).To(Equal("3"))

		lq := &unstructured.Unstructured{}
		lq.SetGroupVersionKind(pkgkueue.LocalQueueGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: pkgkueue.QueueName(name), Namespace: pipelinesNS,
		}, lq)).To(Succeed())
		clusterQueueRef, _, _ := unstructured.NestedString(lq.Object, "spec", "clusterQueue")
		Expect(clusterQueueRef).To(Equal(pkgkueue.QueueName(name)))

		got := &platformv1alpha1.Tenant{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		found2 := false
		for _, c := range got.Status.Conditions {
			if c.Type == conditionKueueQueuesReady {
				found2 = true
				Expect(c.Status).To(Equal(metav1.ConditionTrue))
			}
		}
		Expect(found2).To(BeTrue(), "expected a KueueQueuesReady condition")
	})

	It("leaves Kueue queues untouched when KueueEnabled is false (default posture)", func() {
		name := "tenant-nokueue-" + randSuffix()
		tenant := &platformv1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: name}}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })

		r := &TenantReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		key := types.NamespacedName{Name: name}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		cq := &unstructured.Unstructured{}
		cq.SetGroupVersionKind(pkgkueue.ClusterQueueGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: pkgkueue.QueueName(name)}, cq)).NotTo(Succeed())
	})
})

var _ = Describe("Tenant Controller (scaffold smoke test)", func() {
	Context("When reconciling a resource", func() {
		const resourceName = "test-resource-scaffold"

		typeNamespacedName := types.NamespacedName{Name: resourceName}
		tenant := &platformv1alpha1.Tenant{}

		BeforeEach(func() {
			err := k8sClient.Get(ctx, typeNamespacedName, tenant)
			if err != nil {
				resource := &platformv1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: resourceName}}
				Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			}
		})

		AfterEach(func() {
			resource := &platformv1alpha1.Tenant{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, resource)).To(Succeed())
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})

		It("should successfully reconcile the resource", func() {
			controllerReconciler := &TenantReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := controllerReconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
		})
	})
})
