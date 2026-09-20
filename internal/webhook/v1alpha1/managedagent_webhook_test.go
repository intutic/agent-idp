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
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

var uniqueCounter int

// uniqueName returns a distinct object name per call, so specs that create cluster-scoped
// objects (Tenant) don't collide across runs within this suite.
func uniqueName(prefix string) string {
	uniqueCounter++
	return fmt.Sprintf("%s-%d", prefix, uniqueCounter)
}

// This file exercises the ManagedAgent mutating+validating webhooks end-to-end through the
// live envtest API server (see webhook_suite_test.go — a real manager runs both webhooks,
// wired with WebhookInstallOptions), rather than calling the validator/defaulter structs in
// isolation. That's deliberate: it's the only way to prove the *admission chain* — not just
// the Go logic — actually rejects or defaults as designed.
var _ = Describe("ManagedAgent Webhook", func() {
	minimalAgent := func(name, namespace string) *platformv1alpha1.ManagedAgent {
		return &platformv1alpha1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: platformv1alpha1.ManagedAgentSpec{
				Harness: platformv1alpha1.HarnessSpec{Type: "Declarative"},
				Model: platformv1alpha1.ModelSpec{
					Backend:  "ExternalAPI",
					Provider: testProviderAnthropic,
					Model:    "claude-sonnet",
				},
			},
		}
	}

	Context("defaulting", func() {
		It("defaults guardrails.policyRef and stamps the injection label", func() {
			ma := minimalAgent(uniqueName("defaults"), testNamespace)
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

			got := &platformv1alpha1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), got)).To(Succeed())
			Expect(got.Spec.Guardrails.PolicyRef).To(Equal(defaultGuardrailPolicyName))
			Expect(got.Labels).To(HaveKeyWithValue(platformv1alpha1.LabelInjectGuardian, "true"))
			Expect(got.Spec.Sandbox.WarmPool).To(BeEmpty(), "sandbox disabled: no warm pool default expected")
		})

		It("defaults sandbox.warmPool to the shared pool for a catalog harness", func() {
			ma := minimalAgent(uniqueName("warmpool"), testNamespace)
			ma.Spec.Harness = platformv1alpha1.HarnessSpec{Type: "OpenHands"}
			ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true}
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

			got := &platformv1alpha1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), got)).To(Succeed())
			Expect(got.Spec.Sandbox.WarmPool).To(Equal(defaultWarmPoolName))
		})

		It("leaves sandbox.warmPool empty for a Custom harness (its image can't share the shared pool)", func() {
			ma := minimalAgent(uniqueName("warmpool-custom"), testNamespace)
			ma.Spec.Harness = platformv1alpha1.HarnessSpec{Type: testHarnessTypeCustom, Image: testHarnessImage}
			ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true}
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

			got := &platformv1alpha1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), got)).To(Succeed())
			Expect(got.Spec.Sandbox.WarmPool).To(BeEmpty(),
				"Custom harnesses fall back to the sandbox sub-reconciler's auto-created per-agent pool")
		})

		It("infers tenantRef from the Workspace bound to the object's namespace", func() {
			ns := uniqueName("ns-tenant-infer")
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())

			tenantName := uniqueName("tenant")
			tenant := &platformv1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: tenantName}}
			Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })

			ws := &platformv1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: "ws", Namespace: ns},
				Spec:       platformv1alpha1.WorkspaceSpec{TenantRef: tenantName},
			}
			Expect(k8sClient.Create(ctx, ws)).To(Succeed())

			ma := minimalAgent(uniqueName("infer"), ns)
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())

			got := &platformv1alpha1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), got)).To(Succeed())
			Expect(got.Spec.TenantRef).To(Equal(tenantName))
		})
	})

	Context("validation: tenant lookups are fail-closed", func() {
		It("denies creation when tenantRef does not resolve", func() {
			ma := minimalAgent(uniqueName("bad-tenant"), testNamespace)
			ma.Spec.TenantRef = "does-not-exist"
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("resolving tenantRef"))
		})

		It("denies runc sandboxes for a tenant whose isolationMode requires stronger isolation", func() {
			tenantName := uniqueName("hard-isolation-tenant")
			tenant := &platformv1alpha1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: tenantName},
				Spec:       platformv1alpha1.TenantSpec{IsolationMode: "cluster"},
			}
			Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })

			ma := minimalAgent(uniqueName("runc-denied"), testNamespace)
			ma.Spec.TenantRef = tenantName
			ma.Spec.Harness = platformv1alpha1.HarnessSpec{Type: testHarnessTypeCustom, Image: testHarnessImage}
			ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true, Runtime: sandboxRuntimeRunc}

			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(sandboxRuntimeRunc))
		})

		It("allows runc sandboxes for a namespace-isolated tenant", func() {
			tenantName := uniqueName("soft-isolation-tenant")
			tenant := &platformv1alpha1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: tenantName},
				Spec:       platformv1alpha1.TenantSpec{IsolationMode: "namespace"},
			}
			Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })

			ma := minimalAgent(uniqueName("runc-allowed"), testNamespace)
			ma.Spec.TenantRef = tenantName
			ma.Spec.Harness = platformv1alpha1.HarnessSpec{Type: testHarnessTypeCustom, Image: testHarnessImage}
			ma.Spec.Sandbox = platformv1alpha1.SandboxSpec{Enabled: true, Runtime: sandboxRuntimeRunc}

			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		})
	})

	Context("validation: ModelRoute/ProviderPolicy re-check (shared with the ModelRoute webhook)", func() {
		It("denies a ManagedAgent whose ModelRoute is denied by the LIVE ProviderPolicy state", func() {
			// A ModelRoute can only ever be created while it satisfies its ProviderPolicy
			// (the ModelRoute webhook enforces that at ModelRoute-creation time), so the
			// only way to exercise the ManagedAgent-side re-check is to narrow the policy
			// AFTER a valid ModelRoute already exists — proving the check reads live
			// policy state rather than trusting the ModelRoute's already-passed validation.
			pp := &platformv1alpha1.ProviderPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("pp-route-check"), Namespace: testNamespace},
				Spec:       platformv1alpha1.ProviderPolicySpec{AllowedProviders: []string{testProviderAnthropic, testProviderOpenAI}},
			}
			Expect(k8sClient.Create(ctx, pp)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, pp) })

			mr := &platformv1alpha1.ModelRoute{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("mr-route-check"), Namespace: testNamespace},
				Spec:       platformv1alpha1.ModelRouteSpec{Preference: []string{testProviderAnthropic}, ProviderPolicyRef: pp.Name},
			}
			Expect(k8sClient.Create(ctx, mr)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, mr) })

			pp.Spec.AllowedProviders = []string{testProviderOpenAI} // anthropic no longer allowed
			Expect(k8sClient.Update(ctx, pp)).To(Succeed())

			ma := minimalAgent(uniqueName("route-denied"), testNamespace)
			ma.Spec.Model.ModelRouteRef = mr.Name
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("denies"))
		})
	})

	Context("validation: data residency (M23)", func() {
		residentTenant := func(residency string) string {
			tenant := &platformv1alpha1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("resident-tenant")},
				Spec:       platformv1alpha1.TenantSpec{Residency: residency},
			}
			Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })
			return tenant.Name
		}

		It("denies an EU-resident tenant's agent calling a US-hosted provider directly", func() {
			ma := minimalAgent(uniqueName("eu-us-provider"), testNamespace)
			ma.Spec.TenantRef = residentTenant("eu")
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(`provider "anthropic" is hosted in US, which violates data residency "EU"`))
		})

		It("allows an EU-resident tenant's agent calling an EU-hosted provider", func() {
			ma := minimalAgent(uniqueName("eu-eu-provider"), testNamespace)
			ma.Spec.TenantRef = residentTenant("EU")
			ma.Spec.Model.Provider = "mistral"
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		})

		It("denies when the ModelRoute's ProviderPolicy residency conflicts with the tenant's", func() {
			pp := &platformv1alpha1.ProviderPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("pp-us-residency"), Namespace: testNamespace},
				Spec: platformv1alpha1.ProviderPolicySpec{
					AllowedProviders: []string{testProviderOpenAI}, DataResidency: "US",
				},
			}
			Expect(k8sClient.Create(ctx, pp)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, pp) })
			mr := &platformv1alpha1.ModelRoute{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("mr-us"), Namespace: testNamespace},
				Spec:       platformv1alpha1.ModelRouteSpec{Preference: []string{testProviderOpenAI}, ProviderPolicyRef: pp.Name},
			}
			Expect(k8sClient.Create(ctx, mr)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, mr) })

			ma := minimalAgent(uniqueName("residency-conflict"), testNamespace)
			ma.Spec.TenantRef = residentTenant("eu")
			ma.Spec.Model.ModelRouteRef = mr.Name
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(`dataResidency "US" conflicts with tenant residency "eu"`))
		})
	})

	Context("validation: fleet placement residency (M23)", func() {
		placedAgent := func(residency string, claimValues ...string) *platformv1alpha1.ManagedAgent {
			tenant := &platformv1alpha1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("placed-tenant")},
				Spec:       platformv1alpha1.TenantSpec{Residency: residency},
			}
			Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })
			ma := minimalAgent(uniqueName("placed"), testNamespace)
			ma.Spec.TenantRef = tenant.Name
			ma.Spec.Model.Provider = "mistral"
			ma.Spec.Placement = &platformv1alpha1.PlacementSpec{ClusterSet: "agentidp-fleet"}
			if len(claimValues) > 0 {
				ma.Spec.Placement.RequiredClaims = []platformv1alpha1.PlacementClaim{
					{Name: "jurisdiction.agentidp.io", Values: claimValues},
				}
			}
			return ma
		}

		It("denies a jurisdiction claim that contradicts the tenant's residency", func() {
			err := k8sClient.Create(ctx, placedAgent("eu", "EU", "US"))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("placement requires jurisdiction.agentidp.io=US, but residency confines this agent to jurisdiction EU"))
		})

		It("allows a matching jurisdiction claim, in any case", func() {
			ma := placedAgent("EU", "eu")
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		})

		It("allows any claim when the tenant has no residency", func() {
			ma := placedAgent("", "US")
			ma.Spec.Model.Provider = testProviderOpenAI
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		})
	})

	Context("validation: dangling tools[].toolBindingRef (M13)", func() {
		It("denies creation when a tool's toolBindingRef does not resolve", func() {
			ma := minimalAgent(uniqueName("dangling-toolbinding"), testNamespace)
			ma.Spec.Tools = []platformv1alpha1.ToolSpec{
				{Name: "some-tool", Kind: "RemoteMCPServer", ToolBindingRef: "does-not-exist"},
			}
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("toolBindingRef"))
		})

		It("allows creation when a tool's toolBindingRef resolves", func() {
			tb := &platformv1alpha1.ToolBinding{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("real-toolbinding"), Namespace: testNamespace},
				Spec: platformv1alpha1.ToolBindingSpec{
					AgentRef: "irrelevant-for-this-check",
					ToolRef:  platformv1alpha1.ToolBindingToolRef{Kind: "RemoteMCPServer", Name: "some-server"},
				},
			}
			Expect(k8sClient.Create(ctx, tb)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, tb) })

			ma := minimalAgent(uniqueName("resolved-toolbinding"), testNamespace)
			ma.Spec.Tools = []platformv1alpha1.ToolSpec{
				{Name: "some-tool", Kind: "RemoteMCPServer", ToolBindingRef: tb.Name},
			}
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		})

		It("allows creation when no tool has a toolBindingRef", func() {
			ma := minimalAgent(uniqueName("no-toolbindingref"), testNamespace)
			ma.Spec.Tools = []platformv1alpha1.ToolSpec{
				{Name: "public-tool", Kind: "Service", URL: "http://public-tool.default.svc:9090"},
			}
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		})

		It("never blocks finalizer removal on a deleting object, even if its toolBindingRef target is gone", func() {
			// Regression test for a real deadlock found live (kind, Aug 2026): finalizer
			// removal is itself an Update, so without this exemption it re-runs
			// validateToolBindingRefs against a now-deleted ToolBinding and denies
			// forever — the object never leaves Terminating.
			tb := &platformv1alpha1.ToolBinding{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("doomed-toolbinding"), Namespace: testNamespace},
				Spec: platformv1alpha1.ToolBindingSpec{
					AgentRef: "irrelevant-for-this-check",
					ToolRef:  platformv1alpha1.ToolBindingToolRef{Kind: "RemoteMCPServer", Name: "some-server"},
				},
			}
			Expect(k8sClient.Create(ctx, tb)).To(Succeed())

			ma := minimalAgent(uniqueName("finalizer-deadlock"), testNamespace)
			ma.Spec.Tools = []platformv1alpha1.ToolSpec{
				{Name: "some-tool", Kind: "RemoteMCPServer", ToolBindingRef: tb.Name},
			}
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())

			// Simulate what ManagedAgentReconciler does on first pass: add the cleanup
			// finalizer, itself an Update subject to this same validator.
			ma.Finalizers = append(ma.Finalizers, platformv1alpha1.Finalizer)
			Expect(k8sClient.Update(ctx, ma)).To(Succeed())

			// Delete the ToolBinding out from under the ManagedAgent's still-live spec ref.
			Expect(k8sClient.Delete(ctx, tb)).To(Succeed())

			// Delete the ManagedAgent — with a finalizer present, this only stamps
			// deletionTimestamp; it does not remove the object yet.
			Expect(k8sClient.Delete(ctx, ma)).To(Succeed())

			got := &platformv1alpha1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), got)).To(Succeed())
			Expect(got.DeletionTimestamp).NotTo(BeNil())

			// The critical assertion: removing the finalizer must succeed even though
			// spec.tools[].toolBindingRef no longer resolves — this is the exact update
			// that deadlocked live before the DeletionTimestamp exemption was added.
			got.Finalizers = nil
			Expect(k8sClient.Update(ctx, got)).To(Succeed())

			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), &platformv1alpha1.ManagedAgent{})
			}).ShouldNot(Succeed(), "object should be fully deleted once its last finalizer clears")
		})
	})
})
