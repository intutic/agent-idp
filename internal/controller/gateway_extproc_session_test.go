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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

var _ = Describe("GatewayExtProcSessionBroker", func() {
	var b *GatewayExtProcSessionBroker

	BeforeEach(func() {
		b = &GatewayExtProcSessionBroker{Client: k8sClient}
	})

	It("mints a new AgentSession owned by the ManagedAgent, on first-seen contextId", func() {
		ma := newTestManagedAgent("session-mint-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		name, err := b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-abc")
		Expect(err).NotTo(HaveOccurred())
		Expect(name).NotTo(BeEmpty())

		session := &platformv1alpha1.AgentSession{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ma.Namespace, Name: name}, session)).To(Succeed())
		Expect(session.Spec.AgentRef).To(Equal(ma.Name))
		Expect(session.Spec.ContextID).To(Equal("conv-abc"))
		Expect(session.Labels).To(HaveKeyWithValue("platform.agentidp.io/agent", ma.Name))

		owners := session.GetOwnerReferences()
		Expect(owners).To(HaveLen(1))
		Expect(owners[0].Name).To(Equal(ma.Name))
		Expect(owners[0].Kind).To(Equal("ManagedAgent"))
	})

	It("returns the same session name on a second call with the same contextId (idempotent)", func() {
		ma := newTestManagedAgent("session-idempotent-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		first, err := b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-same")
		Expect(err).NotTo(HaveOccurred())
		second, err := b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-same")
		Expect(err).NotTo(HaveOccurred())
		Expect(second).To(Equal(first))

		list := &platformv1alpha1.AgentSessionList{}
		Expect(k8sClient.List(ctx, list, client.InNamespace(ma.Namespace))).To(Succeed())
		count := 0
		for _, s := range list.Items {
			if s.Spec.AgentRef == ma.Name && s.Spec.ContextID == "conv-same" {
				count++
			}
		}
		Expect(count).To(Equal(1))
	})

	It("mints distinct sessions for distinct contextIds on the same agent", func() {
		ma := newTestManagedAgent("session-distinct-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		nameA, err := b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-a")
		Expect(err).NotTo(HaveOccurred())
		nameB, err := b.EnsureSession(ctx, ma.Namespace, ma.Name, "conv-b")
		Expect(err).NotTo(HaveOccurred())
		Expect(nameA).NotTo(Equal(nameB))
	})

	It("errors when the ManagedAgent doesn't exist", func() {
		_, err := b.EnsureSession(ctx, testDefaultNamespace, "does-not-exist-"+randSuffix(), "conv-x")
		Expect(err).To(HaveOccurred())
	})
})
