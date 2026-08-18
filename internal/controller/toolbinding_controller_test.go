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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/kagent"
)

// newTestManagedAgent creates a minimal valid ManagedAgent (Declarative/ExternalAPI, the
// same shape as test/fixtures/valid/managedagent-externalapi.yaml) under name in the
// default namespace, returning it after creation.
func newTestManagedAgent(name string) *platformv1alpha1.ManagedAgent {
	ma := &platformv1alpha1.ManagedAgent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: platformv1alpha1.ManagedAgentSpec{
			Harness: platformv1alpha1.HarnessSpec{Type: platformv1alpha1.HarnessTypeDeclarative},
			Model: platformv1alpha1.ModelSpec{
				Backend:  platformv1alpha1.ModelBackendExternalAPI,
				Provider: "anthropic",
				Model:    "claude-sonnet",
			},
		},
	}
	Expect(k8sClient.Create(ctx, ma)).To(Succeed())
	return ma
}

// newTestRemoteMCPServer pre-creates a kagent RemoteMCPServer object in namespace ns —
// ToolBindingReconciler never provisions one itself (see toolbinding_controller.go's type
// doc: the CRD requires url+description, which ToolBindingSpec doesn't carry), so every
// test that exercises the RemoteMCPServer path needs one to already exist, matching how a
// real cluster would have one created by an admin or a future MCP-catalog milestone.
func newTestRemoteMCPServer(ns, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(kagent.RemoteMCPServerGVK)
	u.SetName(name)
	u.SetNamespace(ns)
	Expect(unstructured.SetNestedMap(u.Object, map[string]any{
		"description": "test double",
		"url":         "http://mock-mcp.agentidp-system.svc.cluster.local:8080/mcp",
	}, "spec")).To(Succeed())
	Expect(k8sClient.Create(ctx, u)).To(Succeed())
	return u
}

var _ = Describe("ToolBindingReconciler", func() {
	It("resolves credentials and patches an existing RemoteMCPServer's headersFrom", func() {
		suffix := randSuffix()
		agentName := "tb-agent-" + suffix
		toolName := "tb-tool-" + suffix
		bindingName := "tb-binding-" + suffix

		newTestManagedAgent(agentName)
		newTestRemoteMCPServer("default", toolName)

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "tb-cred-source-" + suffix, Namespace: "default"},
			Data:       map[string][]byte{kagent.RemoteMCPServerCredentialKey: []byte("s3cr3t-token")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())

		tb := &platformv1alpha1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: bindingName, Namespace: "default"},
			Spec: platformv1alpha1.ToolBindingSpec{
				AgentRef:         agentName,
				ToolRef:          platformv1alpha1.ToolBindingToolRef{Kind: "RemoteMCPServer", Name: toolName},
				CredentialSource: "secret",
				SecretRef:        secret.Name,
			},
		}
		Expect(k8sClient.Create(ctx, tb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tb) })

		r := &ToolBindingReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		key := types.NamespacedName{Namespace: "default", Name: bindingName}

		// First pass adds the finalizer and requeues; second pass does the real work —
		// same two-pass shape as every other reconciler's finalizer-add-then-work test.
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &platformv1alpha1.ToolBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Finalizers).To(ContainElement(platformv1alpha1.Finalizer))
		Expect(conditionTrue(got.Status.Conditions, conditionToolBindingBound)).To(BeTrue())
		Expect(conditionTrue(got.Status.Conditions, conditionToolBindingCredentialReady)).To(BeTrue())
		Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
		Expect(got.Status.CredentialSecret).To(Equal(credentialSecretName(got)))
		Expect(got.Status.ChildResources).To(HaveLen(2))

		projected := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: got.Status.CredentialSecret}, projected)).To(Succeed())
		Expect(projected.Data[kagent.RemoteMCPServerCredentialKey]).To(Equal([]byte("s3cr3t-token")))
		Expect(projected.OwnerReferences).To(HaveLen(1))
		Expect(projected.OwnerReferences[0].Name).To(Equal(bindingName))

		liveTool := &unstructured.Unstructured{}
		liveTool.SetGroupVersionKind(kagent.RemoteMCPServerGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: toolName}, liveTool)).To(Succeed())
		headersFrom, found, err := unstructured.NestedSlice(liveTool.Object, "spec", "headersFrom")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(headersFrom).To(HaveLen(1))
		header := headersFrom[0].(map[string]any)
		Expect(header["name"]).To(Equal(kagent.RemoteMCPServerHeaderName))
		valueFrom := header["valueFrom"].(map[string]any)
		Expect(valueFrom["name"]).To(Equal(got.Status.CredentialSecret))
		// Adopting a pre-existing object must not steal ownership of fields this
		// controller doesn't manage — url/description must survive untouched.
		liveURL, _, _ := unstructured.NestedString(liveTool.Object, "spec", "url")
		Expect(liveURL).To(Equal("http://mock-mcp.agentidp-system.svc.cluster.local:8080/mcp"))

		// Teardown: deleting the binding must not error, and its finalizer must clear.
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, &platformv1alpha1.ToolBinding{})).To(HaveOccurred())
	})

	It("reports CredentialReady=False/SecretMissing when spec.secretRef doesn't exist", func() {
		suffix := randSuffix()
		agentName := "tb-agent-" + suffix
		toolName := "tb-tool-" + suffix
		bindingName := "tb-binding-" + suffix

		newTestManagedAgent(agentName)
		newTestRemoteMCPServer("default", toolName)

		tb := &platformv1alpha1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: bindingName, Namespace: "default"},
			Spec: platformv1alpha1.ToolBindingSpec{
				AgentRef:         agentName,
				ToolRef:          platformv1alpha1.ToolBindingToolRef{Kind: "RemoteMCPServer", Name: toolName},
				CredentialSource: "secret",
				SecretRef:        "does-not-exist-" + suffix,
			},
		}
		Expect(k8sClient.Create(ctx, tb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tb) })

		r := &ToolBindingReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		key := types.NamespacedName{Namespace: "default", Name: bindingName}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &platformv1alpha1.ToolBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(conditionTrue(got.Status.Conditions, conditionToolBindingBound)).To(BeTrue())
		cond := findCondition(got.Status.Conditions, conditionToolBindingCredentialReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("SecretMissing"))
	})

	It("reports CredentialReady=Unknown/SpiffeDeferred for credentialSource=spiffe", func() {
		suffix := randSuffix()
		agentName := "tb-agent-" + suffix
		bindingName := "tb-binding-" + suffix

		newTestManagedAgent(agentName)

		tb := &platformv1alpha1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: bindingName, Namespace: "default"},
			Spec: platformv1alpha1.ToolBindingSpec{
				AgentRef:         agentName,
				ToolRef:          platformv1alpha1.ToolBindingToolRef{Kind: "Service", Name: "some-service-" + suffix},
				CredentialSource: "spiffe",
			},
		}
		Expect(k8sClient.Create(ctx, tb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tb) })

		r := &ToolBindingReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		key := types.NamespacedName{Namespace: "default", Name: bindingName}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &platformv1alpha1.ToolBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		// Service kind with no matching Service object -> Bound=False; this test only
		// cares about the CredentialReady=Unknown/SpiffeDeferred contract.
		cond := findCondition(got.Status.Conditions, conditionToolBindingCredentialReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionUnknown))
		Expect(cond.Reason).To(Equal("SpiffeDeferred"))
	})

	It("reports Bound=False/AgentNotFound when spec.agentRef doesn't resolve", func() {
		suffix := randSuffix()
		bindingName := "tb-binding-" + suffix

		tb := &platformv1alpha1.ToolBinding{
			ObjectMeta: metav1.ObjectMeta{Name: bindingName, Namespace: "default"},
			Spec: platformv1alpha1.ToolBindingSpec{
				AgentRef: "does-not-exist-" + suffix,
				ToolRef:  platformv1alpha1.ToolBindingToolRef{Kind: "Service", Name: "irrelevant"},
			},
		}
		Expect(k8sClient.Create(ctx, tb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tb) })

		r := &ToolBindingReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		key := types.NamespacedName{Namespace: "default", Name: bindingName}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &platformv1alpha1.ToolBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		cond := findCondition(got.Status.Conditions, conditionToolBindingBound)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("AgentNotFound"))
	})
})

// findCondition returns the named condition or nil — a small local helper mirroring
// meta.FindStatusCondition's shape without importing k8s.io/apimachinery/pkg/api/meta here,
// since this file already imports metav1 directly for the Condition type comparisons above.
func findCondition(conditions []metav1.Condition, condType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == condType {
			return &conditions[i]
		}
	}
	return nil
}
