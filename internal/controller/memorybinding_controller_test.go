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
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/memory"
)

// fakeMemoryProvisioner is an in-memory memory.Provisioner double — the registry (per this
// package's own Register/Get/Names shape) makes this trivial: this test overrides whatever
// cmd/main.go would normally register for MemoryProviderPgvector with this fake, exactly
// the way fakePipelineRunner (modelartifact_controller_test.go) stands in for Argo. State is
// keyed by binding name throughout, so distinct randSuffix()-named specs never collide even
// though every spec shares this one process-wide registry entry.
type fakeMemoryProvisioner struct {
	mu            sync.Mutex
	provisionErr  map[string]error
	usage         map[string]memory.Usage
	provisionN    map[string]int
	deprovisioned map[string]bool
}

func newFakeMemoryProvisioner() *fakeMemoryProvisioner {
	return &fakeMemoryProvisioner{
		provisionErr:  map[string]error{},
		usage:         map[string]memory.Usage{},
		provisionN:    map[string]int{},
		deprovisioned: map[string]bool{},
	}
}

func (f *fakeMemoryProvisioner) Provision(_ context.Context, _ *platformv1beta1.MemoryClass, mb *platformv1beta1.MemoryBinding) (memory.ProvisionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.provisionN[mb.Name]++
	if err, ok := f.provisionErr[mb.Name]; ok {
		return memory.ProvisionResult{}, err
	}
	return memory.ProvisionResult{
		Collection: "fake_schema_" + mb.Name,
		Credential: map[string][]byte{"dsn": []byte("postgres://fake/" + mb.Name)},
	}, nil
}

func (f *fakeMemoryProvisioner) Usage(_ context.Context, _ *platformv1beta1.MemoryClass, mb *platformv1beta1.MemoryBinding) (memory.Usage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.usage[mb.Name], nil
}

func (f *fakeMemoryProvisioner) Deprovision(_ context.Context, _ *platformv1beta1.MemoryClass, mb *platformv1beta1.MemoryBinding) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deprovisioned[mb.Name] = true
	return nil
}

func (f *fakeMemoryProvisioner) provisionCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.provisionN[name]
}

func (f *fakeMemoryProvisioner) wasDeprovisioned(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deprovisioned[name]
}

func (f *fakeMemoryProvisioner) setUsage(name string, u memory.Usage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usage[name] = u
}

var testFakeMemoryProvisioner = newFakeMemoryProvisioner()

func init() {
	memory.Register(platformv1beta1.MemoryProviderPgvector, func() memory.Provisioner { return testFakeMemoryProvisioner })
}

var _ = Describe("MemoryBindingReconciler", func() {
	reconciler := &MemoryBindingReconciler{KagentAPI: kagent.V1alpha3}

	BeforeEach(func() {
		reconciler.Client = k8sClient
		reconciler.Scheme = k8sClient.Scheme()
	})

	newClass := func(name string) *platformv1beta1.MemoryClass {
		class := &platformv1beta1.MemoryClass{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: platformv1beta1.MemoryClassSpec{
				Provider: platformv1beta1.MemoryProviderPgvector,
				Provisioner: platformv1beta1.MemoryClassProvisioner{
					Endpoint:       "pgvector.example.com:5432",
					AdminSecretRef: platformv1beta1.MemoryClassAdminSecretRef{Name: "admin", Namespace: testDefaultNamespace},
				},
			},
		}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		return class
	}

	newBinding := func(name, classRef string) *platformv1beta1.MemoryBinding {
		mb := &platformv1beta1.MemoryBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.MemoryBindingSpec{
				AgentRef:       "some-agent",
				MemoryClassRef: classRef,
				Scope:          platformv1beta1.MemoryScopeSession,
			},
		}
		Expect(k8sClient.Create(ctx, mb)).To(Succeed())
		return mb
	}

	reconcileTwice := func(namespace, name string) *platformv1beta1.MemoryBinding {
		key := types.NamespacedName{Namespace: namespace, Name: name}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &platformv1beta1.MemoryBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		return got
	}

	It("provisions a binding, projects its credential Secret, and reaches Ready — exactly once", func() {
		suffix := randSuffix()
		class := newClass("mc-" + suffix)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		mb := newBinding("mb-lifecycle-"+suffix, class.Name)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mb) })

		got := reconcileTwice(testDefaultNamespace, mb.Name)
		Expect(got.Status.Collection).To(Equal("fake_schema_" + mb.Name))
		Expect(got.Status.CredentialSecret).To(Equal(mb.Name + "-memory"))
		Expect(conditionStatus(got.Status.Conditions, conditionMemoryBindingProvisioned)).To(Equal(metav1.ConditionTrue))
		Expect(conditionStatus(got.Status.Conditions, conditionMemoryBindingCredentialReady)).To(Equal(metav1.ConditionTrue))
		Expect(conditionStatus(got.Status.Conditions, platformv1beta1.ConditionReady)).To(Equal(metav1.ConditionTrue))

		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: got.Status.CredentialSecret}, secret)).To(Succeed())
		Expect(string(secret.Data["dsn"])).To(Equal("postgres://fake/" + mb.Name))
		Expect(secret.OwnerReferences).To(HaveLen(1))
		Expect(secret.OwnerReferences[0].Name).To(Equal(mb.Name))

		// A third reconcile must NOT re-provision — the provision-once contract
		// (memory.Provisioner's own doc: a generated credential isn't safely
		// re-requestable once already recorded).
		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: mb.Name}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(testFakeMemoryProvisioner.provisionCount(mb.Name)).To(Equal(1))
	})

	It("wires a per-binding RemoteMCPServer once provisioned, when MemoryMCPServiceName is configured", func() {
		reconciler.MemoryMCPServiceName = "memory-mcp"
		reconciler.MemoryMCPServiceNamespace = "agentidp-system"
		DeferCleanup(func() {
			reconciler.MemoryMCPServiceName = ""
			reconciler.MemoryMCPServiceNamespace = ""
		})

		suffix := randSuffix()
		class := newClass("mc-" + suffix)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		mb := newBinding("mb-mcp-"+suffix, class.Name)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mb) })

		reconcileTwice(testDefaultNamespace, mb.Name)

		server := &unstructured.Unstructured{}
		server.SetGroupVersionKind(kagent.V1alpha3.RemoteMCPServerGVK())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: mb.Name + memoryMCPServerSuffix}, server)).To(Succeed())
		url, _, _ := unstructured.NestedString(server.Object, "spec", "url")
		Expect(url).To(Equal("http://memory-mcp.agentidp-system.svc.cluster.local/mcp/" + testDefaultNamespace + "/" + mb.Name))

		By("the binding has a memory-mcp token of its own, which the server sends as a bearer")
		tokenKey := types.NamespacedName{Namespace: testDefaultNamespace, Name: memory.MCPTokenSecretName(mb.Name)}
		token := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, tokenKey, token)).To(Succeed())
		raw := string(token.Data[kagent.RemoteMCPServerCredentialKey])
		Expect(raw).To(HaveLen(64), "32 random bytes, hex")
		Expect(string(token.Data[kagent.RemoteMCPServerAuthorizationKey])).To(Equal("Bearer " + raw))
		headers, _, _ := unstructured.NestedSlice(server.Object, "spec", "headersFrom")
		Expect(headers).To(HaveLen(1))
		vf := headers[0].(map[string]any)["valueFrom"].(map[string]any)
		Expect(vf["name"]).To(Equal(tokenKey.Name))
		Expect(vf["key"]).To(Equal(kagent.RemoteMCPServerAuthorizationKey))

		By("the token is kept across reconciles, not regenerated")
		reconcileTwice(testDefaultNamespace, mb.Name)
		Expect(k8sClient.Get(ctx, tokenKey, token)).To(Succeed())
		Expect(string(token.Data[kagent.RemoteMCPServerCredentialKey])).To(Equal(raw))
	})

	It("reports Provisioned=False/ClassNotFound when memoryClassRef doesn't resolve, and keeps retrying", func() {
		suffix := randSuffix()
		mb := newBinding("mb-classmissing-"+suffix, "does-not-exist-"+suffix)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mb) })

		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: mb.Name}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0), "a missing class must still be retried, not abandoned")

		got := &platformv1beta1.MemoryBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(conditionStatus(got.Status.Conditions, conditionMemoryBindingProvisioned)).To(Equal(metav1.ConditionFalse))
		Expect(conditionReason(got.Status.Conditions, conditionMemoryBindingProvisioned)).To(Equal("ClassNotFound"))
		Expect(conditionStatus(got.Status.Conditions, platformv1beta1.ConditionReady)).To(Equal(metav1.ConditionFalse))
	})

	It("flips QuotaHealthy to False when usage exceeds the binding's own quota, but Ready stays True (Degraded-style)", func() {
		suffix := randSuffix()
		class := newClass("mc-" + suffix)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })

		maxVectors := int64(100)
		mb := &platformv1beta1.MemoryBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "mb-quota-" + suffix, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.MemoryBindingSpec{
				AgentRef: "some-agent", MemoryClassRef: class.Name, Scope: platformv1beta1.MemoryScopeSession,
				Quota: &platformv1beta1.MemoryQuota{MaxVectors: &maxVectors},
			},
		}
		Expect(k8sClient.Create(ctx, mb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mb) })

		testFakeMemoryProvisioner.setUsage(mb.Name, memory.Usage{Vectors: 500, Bytes: 1024})

		got := reconcileTwice(testDefaultNamespace, mb.Name)
		Expect(got.Status.Usage.Vectors).To(Equal(int64(500)))
		Expect(conditionStatus(got.Status.Conditions, conditionMemoryBindingQuotaHealthy)).To(Equal(metav1.ConditionFalse))
		Expect(conditionStatus(got.Status.Conditions, platformv1beta1.ConditionReady)).To(Equal(metav1.ConditionTrue),
			"QuotaHealthy=False must never block the aggregate Ready — this binding is still fully usable for reads")
	})

	It("deprovisions its schema on delete only when the class's reclaimPolicy is Delete", func() {
		suffix := randSuffix()
		deletePolicy := platformv1beta1.MemoryReclaimPolicyDelete
		class := &platformv1beta1.MemoryClass{
			ObjectMeta: metav1.ObjectMeta{Name: "mc-delete-" + suffix},
			Spec: platformv1beta1.MemoryClassSpec{
				Provider:      platformv1beta1.MemoryProviderPgvector,
				ReclaimPolicy: deletePolicy,
				Provisioner: platformv1beta1.MemoryClassProvisioner{
					Endpoint:       "pgvector.example.com:5432",
					AdminSecretRef: platformv1beta1.MemoryClassAdminSecretRef{Name: "admin", Namespace: testDefaultNamespace},
				},
			},
		}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })

		mb := newBinding("mb-reclaim-"+suffix, class.Name)
		reconcileTwice(testDefaultNamespace, mb.Name)

		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: mb.Name}
		Expect(k8sClient.Delete(ctx, mb)).To(Succeed())
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(testFakeMemoryProvisioner.wasDeprovisioned(mb.Name)).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &platformv1beta1.MemoryBinding{}))).To(BeTrue())
	})

	It("does NOT deprovision on delete when the class's reclaimPolicy is Retain (the default)", func() {
		suffix := randSuffix()
		class := newClass("mc-" + suffix) // ReclaimPolicy left unset -> Retain via CRD default
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })

		mb := newBinding("mb-retain-"+suffix, class.Name)
		reconcileTwice(testDefaultNamespace, mb.Name)

		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: mb.Name}
		Expect(k8sClient.Delete(ctx, mb)).To(Succeed())
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(testFakeMemoryProvisioner.wasDeprovisioned(mb.Name)).To(BeFalse(), "Retain must leave the data alone")
	})

	It("keeps a Provision failure retryable rather than wedging the binding permanently", func() {
		suffix := randSuffix()
		class := newClass("mc-" + suffix)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		mb := newBinding("mb-fails-"+suffix, class.Name)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mb) })

		testFakeMemoryProvisioner.mu.Lock()
		testFakeMemoryProvisioner.provisionErr[mb.Name] = errors.New("admin connection refused")
		testFakeMemoryProvisioner.mu.Unlock()

		got := reconcileTwice(testDefaultNamespace, mb.Name)
		Expect(conditionStatus(got.Status.Conditions, conditionMemoryBindingProvisioned)).To(Equal(metav1.ConditionFalse))
		Expect(conditionReason(got.Status.Conditions, conditionMemoryBindingProvisioned)).To(Equal("ProvisionFailed"))
		Expect(got.Status.Collection).To(BeEmpty())

		testFakeMemoryProvisioner.mu.Lock()
		delete(testFakeMemoryProvisioner.provisionErr, mb.Name)
		testFakeMemoryProvisioner.mu.Unlock()

		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: mb.Name}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(conditionStatus(got.Status.Conditions, conditionMemoryBindingProvisioned)).To(Equal(metav1.ConditionTrue))
	})
})
