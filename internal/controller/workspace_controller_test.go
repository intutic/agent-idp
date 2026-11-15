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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/substrate"
)

var _ = Describe("WorkspaceReconciler", func() {
	const substrateNS = "ate-system-ws-test"
	var (
		r         *WorkspaceReconciler
		kagentNS  string
		tenant    *platformv1beta1.Tenant
		agentNS   string
		workspace *platformv1beta1.Workspace
	)

	reconcile := func() {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(workspace)})
		Expect(err).NotTo(HaveOccurred())
	}
	condition := func(t string) *metav1.Condition {
		live := &platformv1beta1.Workspace{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workspace), live)).To(Succeed())
		for i := range live.Status.Conditions {
			if live.Status.Conditions[i].Type == t {
				return &live.Status.Conditions[i]
			}
		}
		return nil
	}

	BeforeEach(func() {
		suffix := randSuffix()
		kagentNS, agentNS = "kagent-"+suffix, "team-"+suffix
		for _, ns := range []string{kagentNS, agentNS, substrateNS} {
			_ = k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}
		// kagent's own pool, the shape every namespace pool copies.
		source := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "ate.dev/v1", "kind": "WorkerPool",
			"metadata": map[string]any{"name": "kagent-default", "namespace": kagentNS},
			"spec":     map[string]any{"replicas": int64(2), "sandboxClasses": []any{map[string]any{"name": "gvisor"}}, "workerImage": "ghcr.io/kagent-dev/substrate/ateworker-gvisor:v0.2.0-beta5"},
		}}
		Expect(k8sClient.Create(ctx, source)).To(Succeed())
		// Substrate's credential policy as its chart renders it.
		policy := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: substrate.CredentialPolicyConfigMap, Namespace: substrateNS},
			Data:       map[string]string{substrate.CredentialPolicyKey: `policies: [{"allowedNamespaces":["kagent"],"atespace":"kagent"}]` + "\n"},
		}
		_ = k8sClient.Delete(ctx, policy)
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())

		tenant = &platformv1beta1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: "acme-" + suffix},
			Spec:       platformv1beta1.TenantSpec{Quotas: platformv1beta1.TenantQuotas{MaxAgents: 2, MaxGPUs: 1}},
		}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })
		workspace = &platformv1beta1.Workspace{
			ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: agentNS},
			Spec:       platformv1beta1.WorkspaceSpec{TenantRef: tenant.Name},
		}
		Expect(k8sClient.Create(ctx, workspace)).To(Succeed())

		r = &WorkspaceReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			Kagent:    KagentOptions{API: kagent.V1alpha3, Namespace: kagentNS},
			Substrate: SubstrateOptions{Namespace: substrateNS, WorkerReplicas: 1},
		}
	})

	It("labels the namespace, renders the tenant quota, creates the Substrate pool and admits the namespace in the credential policy", func() {
		reconcile() // adds the finalizer
		reconcile()

		ns := &corev1.Namespace{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: agentNS}, ns)).To(Succeed())
		Expect(ns.Labels).To(HaveKeyWithValue(platformv1beta1.LabelTenant, tenant.Name))

		quota := &corev1.ResourceQuota{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: workspaceQuotaName, Namespace: agentNS}, quota)).To(Succeed())
		Expect(quota.Spec.Hard).To(HaveKey(corev1.ResourceName("requests.nvidia.com/gpu")))
		Expect(quota.Spec.Hard).To(HaveKey(corev1.ResourceName("count/managedagents.platform.agentidp.io")))
		Expect(quota.OwnerReferences).To(HaveLen(1))

		pool := &unstructured.Unstructured{}
		pool.SetGroupVersionKind(substrate.WorkerPoolGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "kagent-default", Namespace: agentNS}, pool)).To(Succeed())
		image, _, _ := unstructured.NestedString(pool.Object, "spec", "workerImage")
		replicas, _, _ := unstructured.NestedInt64(pool.Object, "spec", "replicas")
		Expect(image).To(HavePrefix("ghcr.io/kagent-dev/substrate/ateworker-gvisor"))
		Expect(replicas).To(Equal(int64(1)))
		Expect(pool.GetOwnerReferences()).To(HaveLen(1))
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "agentidp-workerpool-kagent-default", Namespace: agentNS}, np)).To(Succeed())
		Expect(np.Spec.PodSelector.MatchLabels).To(HaveKeyWithValue("ate.dev/worker-pool", "kagent-default"))
		Expect(np.OwnerReferences).To(HaveLen(1))
		Expect((&NetworkReconciler{Client: k8sClient, Kagent: r.Kagent}).Reconcile(ctx, &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "any", Namespace: agentNS}})).To(HaveField("Reason", "WorkerPoolNetworkPolicy"))
		Expect((&NetworkReconciler{Client: k8sClient, Kagent: r.Kagent}).Reconcile(ctx, &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "any", Namespace: kagentNS}})).To(HaveField("Reason", "WorkerPoolNetworkPolicyMissing"))

		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: substrate.CredentialPolicyConfigMap, Namespace: substrateNS}, cm)).To(Succeed())
		Expect(cm.Data[substrate.CredentialPolicyKey]).To(ContainSubstring(`"atespace":"` + agentNS + `"`))
		Expect(cm.Data[substrate.CredentialPolicyKey]).To(ContainSubstring(`"atespace":"kagent"`), "the chart's own entries survive the merge")

		Expect(condition(conditionWorkspaceTenantResolved).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(conditionWorkspaceQuotaReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(conditionWorkspaceCredentialPolicy).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(conditionWorkspaceWorkerPoolReady).Reason).To(Equal("WorkerPoolNotReady"), "envtest has no Substrate controller to bring the pool up")
		Expect(condition(conditionWorkspaceReady).Status).To(Equal(metav1.ConditionFalse))

		By("Substrate reports the pool ready → the Workspace is Ready")
		Expect(unstructured.SetNestedField(pool.Object, int64(1), "status", "readyReplicas")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, pool)).To(Succeed())
		reconcile()
		Expect(condition(conditionWorkspaceReady).Status).To(Equal(metav1.ConditionTrue))

		By("deleting the Workspace removes the policy entry and the tenant label")
		Expect(k8sClient.Delete(ctx, workspace)).To(Succeed())
		reconcile()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: substrate.CredentialPolicyConfigMap, Namespace: substrateNS}, cm)).To(Succeed())
		Expect(cm.Data[substrate.CredentialPolicyKey]).NotTo(ContainSubstring(agentNS))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: agentNS}, ns)).To(Succeed())
		Expect(ns.Labels).NotTo(HaveKey(platformv1beta1.LabelTenant))
	})

	It("on OpenShift, lets the namespace's Substrate workers use their SCC, and only there", func() {
		reconcile() // adds the finalizer
		reconcile()
		rb := &rbacv1.RoleBinding{}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: substrateWorkerSCCBinding, Namespace: agentNS}, rb))).
			To(BeTrue(), "no binding without a worker SCC role")

		r.Substrate.WorkerSCCRole = "agentidp-substrate-worker-scc"
		reconcile()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: substrateWorkerSCCBinding, Namespace: agentNS}, rb)).To(Succeed())
		Expect(rb.RoleRef).To(Equal(rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "agentidp-substrate-worker-scc"}))
		Expect(rb.Subjects).To(Equal([]rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: substrate.WorkerServiceAccount, Namespace: agentNS}}))
		Expect(rb.OwnerReferences).To(HaveLen(1))
	})

	It("gives each Substrate SandboxClass in use its own pool, apart from the namespace's Ready, and prunes it when unused", func() {
		readyClass := func(name string, s platformv1beta1.SandboxClassSubstrate) *platformv1beta1.SandboxClass {
			GinkgoHelper()
			class := &platformv1beta1.SandboxClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1beta1.SandboxClassSpec{
				Provider: platformv1beta1.SandboxProviderSubstrate, Substrate: &s}}
			Expect(k8sClient.Create(ctx, class)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
			class.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "BackendInstalled",
				Message: "test", ObservedGeneration: class.Generation, LastTransitionTime: metav1.Now()}}
			Expect(k8sClient.Status().Update(ctx, class)).To(Succeed())
			return class
		}
		agent := func(name, class string) *platformv1beta1.ManagedAgent {
			GinkgoHelper()
			ma := newKagentTestAgent(name)
			ma.Namespace = agentNS
			ma.Spec.Sandbox.ClassName = class
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			return ma
		}
		suffix := agentNS[len("team-"):]
		fast := readyClass("fast-"+suffix, platformv1beta1.SandboxClassSubstrate{SandboxClass: "gvisor", WorkerReplicas: 2})
		vm := readyClass("vm-"+suffix, platformv1beta1.SandboxClassSubstrate{SandboxClass: "microvm"})
		fastAgent := agent("fast-agent", fast.Name)
		agent("vm-agent", vm.Name)
		reconcile()
		reconcile()

		poolName := "kagent-default-" + fast.Name
		pool := &unstructured.Unstructured{}
		pool.SetGroupVersionKind(substrate.WorkerPoolGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: poolName, Namespace: agentNS}, pool)).To(Succeed())
		replicas, _, _ := unstructured.NestedInt64(pool.Object, "spec", "replicas")
		Expect(replicas).To(Equal(int64(2)))
		Expect(pool.GetLabels()).To(HaveKeyWithValue(substrate.SandboxClassLabel, fast.Name))
		Expect(pool.GetLabels()).To(HaveKeyWithValue(substrate.KagentWorkerPoolNameLabel, poolName))
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "agentidp-workerpool-" + poolName, Namespace: agentNS}, np)).To(Succeed())
		Expect((&NetworkReconciler{Client: k8sClient, Kagent: r.Kagent}).Reconcile(ctx, fastAgent)).To(HaveField("Message", ContainSubstring(poolName)))

		By("the microvm class cannot borrow kagent's gVisor image: reported, and no pool")
		vmPool := pool.DeepCopy()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "kagent-default-" + vm.Name, Namespace: agentNS}, vmPool)).NotTo(Succeed())
		c := condition(conditionWorkspaceClassPools)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Message).To(And(ContainSubstring("workerImage"), ContainSubstring(poolName+": 0/2 workers ready")))

		By("the namespace's own pool alone decides Ready")
		def := &unstructured.Unstructured{}
		def.SetGroupVersionKind(substrate.WorkerPoolGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "kagent-default", Namespace: agentNS}, def)).To(Succeed())
		Expect(unstructured.SetNestedField(def.Object, int64(1), "status", "readyReplicas")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, def)).To(Succeed())
		reconcile()
		Expect(condition(conditionWorkspaceReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(conditionWorkspaceClassPools).Status).To(Equal(metav1.ConditionFalse))

		By("a class that stops being Ready keeps the pool its agents run in")
		live := &platformv1beta1.SandboxClass{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(fast), live)).To(Succeed())
		live.Status.Conditions[0].Status = metav1.ConditionFalse
		Expect(k8sClient.Status().Update(ctx, live)).To(Succeed())
		reconcile()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: poolName, Namespace: agentNS}, pool)).To(Succeed())

		By("a pool its agent moved away from stays while a live session was created against it")
		sess := &platformv1beta1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: "drain-sess", Namespace: agentNS},
			Spec: platformv1beta1.AgentSessionSpec{AgentRef: fastAgent.Name, ContextID: "ctx-drain"}}
		Expect(k8sClient.Create(ctx, sess)).To(Succeed())
		sess.Status.WorkerPool = poolName
		Expect(k8sClient.Status().Update(ctx, sess)).To(Succeed())
		Expect(k8sClient.Delete(ctx, fastAgent)).To(Succeed())
		reconcile()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: poolName, Namespace: agentNS}, pool)).To(Succeed(), "a live session runs in it")
		c = condition(conditionWorkspaceClassPools)
		Expect(c.Message).To(ContainSubstring("kept until their sessions end: " + poolName + " (1 live sessions)"))

		By("once the session ends the pool and its policy go")
		now := metav1.Now()
		sess.Status.EndedAt = &now
		Expect(k8sClient.Status().Update(ctx, sess)).To(Succeed())
		reconcile()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: poolName, Namespace: agentNS}, pool)).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "agentidp-workerpool-" + poolName, Namespace: agentNS}, np)).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "kagent-default", Namespace: agentNS}, def)).To(Succeed(), "the default pool stays")
	})

	It("reports TenantNotFound for a dangling tenantRef and does nothing else", func() {
		workspace.Spec.TenantRef = "nobody"
		Expect(k8sClient.Update(ctx, workspace)).To(Succeed())
		reconcile()
		reconcile()
		Expect(condition(conditionWorkspaceTenantResolved).Reason).To(Equal("TenantNotFound"))
		quota := &corev1.ResourceQuota{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: workspaceQuotaName, Namespace: agentNS}, quota)).NotTo(Succeed())
		_ = k8sClient.Delete(ctx, workspace)
		reconcile()
	})

})
