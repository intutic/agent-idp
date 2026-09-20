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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// This file exercises the MemoryBinding validating webhook's residency check end-to-end
// through the live envtest API server, matching ManagedAgent Webhook's own file-level
// convention. Each spec gets its OWN fresh namespace (unlike most webhook specs here, which
// share testNamespace) — a namespace's own Workspace-lookup relies on "exactly one Workspace
// bound to this namespace" (see MemoryBindingCustomValidator.validate's identical logic to
// ManagedAgentCustomDefaulter.inferTenantFromWorkspace), and sharing testNamespace across
// specs would make that invariant depend on unrelated specs' own cleanup ordering.
var _ = Describe("MemoryBinding Webhook", func() {
	newNamespace := func(prefix string) string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: uniqueName(prefix)}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })
		return ns.Name
	}

	newTenant := func(residency string) *platformv1alpha1.Tenant {
		t := &platformv1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: uniqueName("tenant")},
			Spec:       platformv1alpha1.TenantSpec{Residency: residency},
		}
		Expect(k8sClient.Create(ctx, t)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, t) })
		return t
	}

	newWorkspace := func(namespace, tenantRef string) {
		ws := &platformv1alpha1.Workspace{
			ObjectMeta: metav1.ObjectMeta{Name: uniqueName("workspace"), Namespace: namespace},
			Spec:       platformv1alpha1.WorkspaceSpec{TenantRef: tenantRef},
		}
		Expect(k8sClient.Create(ctx, ws)).To(Succeed())
	}

	newClass := func(residency string) *platformv1alpha1.MemoryClass {
		class := &platformv1alpha1.MemoryClass{
			ObjectMeta: metav1.ObjectMeta{Name: uniqueName("mc")},
			Spec: platformv1alpha1.MemoryClassSpec{
				Provider:  platformv1alpha1.MemoryProviderPgvector,
				Residency: residency,
				Provisioner: platformv1alpha1.MemoryClassProvisioner{
					Endpoint:       "pgvector.example.com:5432",
					AdminSecretRef: platformv1alpha1.MemoryClassAdminSecretRef{Name: "admin", Namespace: testNamespace},
				},
			},
		}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		return class
	}

	newBinding := func(namespace, classRef string) *platformv1alpha1.MemoryBinding {
		return &platformv1alpha1.MemoryBinding{
			ObjectMeta: metav1.ObjectMeta{Name: uniqueName("mb"), Namespace: namespace},
			Spec: platformv1alpha1.MemoryBindingSpec{
				AgentRef: "some-agent", MemoryClassRef: classRef, Scope: platformv1alpha1.MemoryScopeSession,
			},
		}
	}

	It("denies a binding whose class residency conflicts with its namespace's own Tenant residency", func() {
		ns := newNamespace("residency-deny")
		tenant := newTenant("eu")
		newWorkspace(ns, tenant.Name)
		class := newClass("us")

		mb := newBinding(ns, class.Name)
		err := k8sClient.Create(ctx, mb)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("residency"))
	})

	It("allows a binding whose class residency matches its namespace's own Tenant residency", func() {
		ns := newNamespace("residency-allow")
		tenant := newTenant("eu")
		newWorkspace(ns, tenant.Name)
		class := newClass("eu")

		mb := newBinding(ns, class.Name)
		Expect(k8sClient.Create(ctx, mb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mb) })
	})

	It("allows a binding when the class declares no residency at all", func() {
		ns := newNamespace("residency-none")
		tenant := newTenant("eu")
		newWorkspace(ns, tenant.Name)
		class := newClass("")

		mb := newBinding(ns, class.Name)
		Expect(k8sClient.Create(ctx, mb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mb) })
	})

	It("denies a binding whose memoryClassRef doesn't resolve at all", func() {
		ns := newNamespace("residency-noclass")
		mb := newBinding(ns, uniqueName("does-not-exist"))
		err := k8sClient.Create(ctx, mb)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("memoryClassRef"))
	})
})
