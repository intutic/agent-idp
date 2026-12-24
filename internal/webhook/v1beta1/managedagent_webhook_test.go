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

package v1beta1

import (
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/fleet"
	"github.com/intutic/agent-idp/pkg/sandbox"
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
	minimalAgent := func(name, namespace string) *platformv1beta1.ManagedAgent {
		return &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: platformv1beta1.ManagedAgentSpec{
				Harness: platformv1beta1.HarnessSpec{Type: "Declarative"},
				Model: platformv1beta1.ModelSpec{
					Backend:  "ExternalAPI",
					Provider: testProviderAnthropic,
					Model:    "claude-sonnet",
				},
			},
		}
	}

	BeforeEach(func() {
		// The chart ships a HarnessClass per built-in type; these tests use two of them.
		ensureHarnessClass("langgraph", platformv1beta1.HarnessClassCapabilities{})
		ensureHarnessClass("openhands", platformv1beta1.HarnessClassCapabilities{Workspace: true})
	})

	Context("sandbox names", func() {
		It("refuses a sandboxed agent whose Sandbox name would pass 63 characters, per scope", func() {
			custom := func(name string, scope platformv1beta1.SandboxScope) *platformv1beta1.ManagedAgent {
				ma := minimalAgent(name, testNamespace)
				ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: "ghcr.io/example/agent@sha256:" + strings.Repeat("a", 64)}
				ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Scope: scope}
				return ma
			}
			v := &ManagedAgentCustomValidator{Client: k8sClient}
			_, err := v.ValidateCreate(ctx, custom(strings.Repeat("a", 56), ""))
			Expect(err).To(MatchError(ContainSubstring("a sandbox agent's name may be at most 55 characters")))
			_, err = v.ValidateCreate(ctx, custom(strings.Repeat("a", 35), platformv1beta1.SandboxScopeSession))
			Expect(err).To(MatchError(ContainSubstring("a per-session sandbox agent's name may be at most 34 characters")))
			Expect(validateSandboxName(custom(strings.Repeat("a", 34), platformv1beta1.SandboxScopeSession))).To(Succeed())
			Expect(validateSandboxName(custom(strings.Repeat("a", 55), ""))).To(Succeed())
		})
	})

	Context("harness classes", func() {
		It("refuses a type naming no HarnessClass, and resolves the class case-insensitively", func() {
			ma := minimalAgent(uniqueName("no-class"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: "NoSuchHarness"}
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(`resolving HarnessClass "nosuchharness"`))

			ensureHarnessClass("my-harness", platformv1beta1.HarnessClassCapabilities{})
			ma = minimalAgent(uniqueName("own-class"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: "My-Harness"}
			Expect(k8sClient.Create(ctx, ma)).To(Succeed(), "type My-Harness runs the class my-harness")
			DeferCleanup(func() { deleteAndWait(ma) })
		})

		It("admits a vendor-hosted model only on a class that speaks the vendor's protocol, in the agent's own guarded sandbox", func() {
			vendorAgent := func(harnessType string) *platformv1beta1.ManagedAgent {
				ma := minimalAgent(uniqueName("vendor"), testNamespace)
				ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: harnessType}
				ma.Spec.Model = platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendVendor,
					Vendor: &platformv1beta1.ModelVendorSpec{Name: "anthropic", CredentialSecretRef: platformv1beta1.SecretKeyRef{Name: "k", Key: "api-key"}}}
				ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
				ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{PolicyRef: "default-guardrails"}
				return ma
			}
			v := &ManagedAgentCustomValidator{Client: k8sClient, Cache: k8sClient}
			_, err := v.validateHarnessClass(ctx, vendorAgent("LangGraph"))
			Expect(err).To(MatchError(ContainSubstring("does not list anthropic in capabilities.vendorModels")))

			ensureHarnessClass("anthropic-cli", platformv1beta1.HarnessClassCapabilities{VendorModels: []string{"anthropic"}})
			ma := vendorAgent("anthropic-cli")
			_, err = v.validateHarnessClass(ctx, ma)
			Expect(err).NotTo(HaveOccurred())
			Expect(validateVendorModel(ma)).To(Succeed())

			ma.Spec.Guardrails.PolicyRef = ""
			Expect(validateVendorModel(ma)).To(MatchError(ContainSubstring("needs guardrails.policyRef")))
			ma = vendorAgent("anthropic-cli")
			ma.Spec.Sandbox.WarmPool = "shared"
			Expect(validateVendorModel(ma)).To(MatchError(ContainSubstring("runs in the agent's own sandbox")))
			ma = vendorAgent(platformv1beta1.HarnessTypeCustom)
			Expect(validateVendorModel(ma)).To(MatchError(ContainSubstring("has no class")))

			By("the CRD holds vendor and backend together")
			ma = vendorAgent("anthropic-cli")
			ma.Spec.Model.Vendor = nil
			err = k8sClient.Create(ctx, ma)
			Expect(err).To(MatchError(ContainSubstring("model.vendor is set exactly when backend is Vendor")))
		})

		It("refuses a UTCP tool on a class that reads no UTCP manuals, and warns about what a class leaves unused", func() {
			utcp := []platformv1beta1.ToolSpec{{Name: "echo", Kind: platformv1beta1.ToolKindUTCP, ToolBindingRef: "echo-binding"}}
			ma := minimalAgent(uniqueName("utcp-on-langgraph"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: "LangGraph"}
			ma.Spec.Tools = utcp
			v := &ManagedAgentCustomValidator{Client: k8sClient, Cache: k8sClient}
			_, err := v.validateHarnessClass(ctx, ma)
			Expect(err).To(MatchError(ContainSubstring("does not list utcp")))

			ensureHarnessClass("utcp-reader", platformv1beta1.HarnessClassCapabilities{ToolProtocols: []string{platformv1beta1.ToolProtocolUTCP}})
			ma.Spec.Harness.Type = "utcp-reader"
			warnings, err := v.validateHarnessClass(ctx, ma)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(ContainElement(ContainSubstring("does not call bound tools")))

			ma = minimalAgent(uniqueName("workspace-on-langgraph"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: "LangGraph"}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Workspace: &platformv1beta1.SandboxWorkspace{Size: resource.MustParse("1Gi")}}
			warnings, err = v.validateHarnessClass(ctx, ma)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(ContainElement(ContainSubstring("does not work in a workspace")))
			ma.Spec.Harness.Type = "OpenHands"
			warnings, err = v.validateHarnessClass(ctx, ma)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty(), "a coding harness works in its workspace")
		})

		It("refuses a sandboxed Declarative harness, which kagent runs", func() {
			ma := minimalAgent(uniqueName("decl-sandboxed"), testNamespace)
			ma.Spec.Sandbox.Enabled = ptr.To(true)
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("a Declarative harness runs in kagent"))
		})
	})

	Context("sandbox classes", func() {
		sandboxClass := func(provider string, isolation string, ready bool) *platformv1beta1.SandboxClass {
			GinkgoHelper()
			class := &platformv1beta1.SandboxClass{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("sc")},
				Spec: platformv1beta1.SandboxClassSpec{Provider: provider, Isolation: isolation}}
			if provider == platformv1beta1.SandboxProviderSubstrate {
				class.Spec.Substrate = &platformv1beta1.SandboxClassSubstrate{SandboxClass: "gvisor"}
			} else {
				class.Spec.AgentSandbox = &platformv1beta1.SandboxClassAgentSandbox{RuntimeClassName: "gvisor"}
			}
			Expect(k8sClient.Create(ctx, class)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
			if ready {
				class.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "BackendInstalled",
					ObservedGeneration: class.Generation, LastTransitionTime: metav1.Now()}}
				Expect(k8sClient.Status().Update(ctx, class)).To(Succeed())
			}
			return class
		}

		It("refuses a class that does not exist, unless the agent is placed elsewhere", func() {
			ma := minimalAgent(uniqueName("no-sc"), testNamespace)
			ma.Spec.Sandbox.ClassName = "no-such-class"
			Expect(k8sClient.Create(ctx, ma)).To(MatchError(ContainSubstring("SandboxClass no-such-class, which does not exist")))

			v := &ManagedAgentCustomValidator{Client: k8sClient, Cache: k8sClient}
			ma.Spec.Placement = &platformv1beta1.PlacementSpec{}
			w, err := v.validateSandboxClass(ctx, ma, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(w).To(ContainElement(ContainSubstring("must exist on the clusters the agent is placed on")))
		})

		It("admits a Declarative agent on a Substrate class, warning while the class is not Ready", func() {
			class := sandboxClass(platformv1beta1.SandboxProviderSubstrate, "", false)
			ma := minimalAgent(uniqueName("sub"), testNamespace)
			ma.Spec.Sandbox.ClassName = class.Name
			v := &ManagedAgentCustomValidator{Client: k8sClient, Cache: k8sClient}
			w, err := v.validateSandboxClass(ctx, ma, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(w).To(ContainElement(ContainSubstring("has not been checked on this cluster yet")))
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })

			By("the class may change to another of the same provider, with a warning about running conversations")
			live := &platformv1beta1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), live)).To(Succeed())
			other := sandboxClass(platformv1beta1.SandboxProviderSubstrate, "", true)
			old := live.DeepCopy()
			live.Spec.Sandbox.ClassName = other.Name
			w, err = v.ValidateUpdate(ctx, old, live)
			Expect(err).NotTo(HaveOccurred())
			Expect(w).To(ContainElement(ContainSubstring("conversations already running stay in " + class.Name + "'s pool")))
			Expect(k8sClient.Update(ctx, live)).To(Succeed())

			By("but not to a class that does not exist, nor to another provider's, nor be removed")
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), live)).To(Succeed())
			live.Spec.Sandbox.ClassName = "no-such-class"
			Expect(k8sClient.Update(ctx, live)).To(MatchError(ContainSubstring("SandboxClass no-such-class, which does not exist")))
			as := sandboxClass(platformv1beta1.SandboxProviderAgentSandbox, "", true)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), live)).To(Succeed())
			live.Spec.Sandbox.ClassName = as.Name
			Expect(k8sClient.Update(ctx, live)).To(HaveOccurred())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), live)).To(Succeed())
			live.Spec.Sandbox.ClassName = ""
			Expect(k8sClient.Update(ctx, live)).To(MatchError(ContainSubstring("sandbox.className cannot be added or removed")))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), live)).To(Succeed())
			live.Spec.Sandbox.ClassName = class.Name
			Expect(k8sClient.Update(ctx, live)).To(Succeed(), "and back again")

			By("an agent whose class is deleted can still be edited, and is only warned")
			Expect(k8sClient.Delete(ctx, class)).To(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), live)).To(Succeed())
			live.Labels["edited"] = "true"
			Expect(k8sClient.Update(ctx, live)).To(Succeed())
		})

		It("defaults sandbox.enabled from the class's provider, and refuses a harness on the wrong one", func() {
			sub := sandboxClass(platformv1beta1.SandboxProviderSubstrate, "", true)
			as := sandboxClass(platformv1beta1.SandboxProviderAgentSandbox, "", true)
			d := &ManagedAgentCustomDefaulter{Client: k8sClient}

			custom := minimalAgent(uniqueName("custom"), testNamespace)
			custom.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: "ghcr.io/example/agent:1"}
			custom.Spec.Sandbox.ClassName = sub.Name
			Expect(d.Default(ctx, custom)).To(Succeed())
			Expect(custom.Spec.Sandbox.Enabled).To(Equal(ptr.To(false)), "a Substrate class runs the harness through kagent")
			custom.Spec.Sandbox.ClassName, custom.Spec.Sandbox.Enabled = as.Name, nil
			Expect(d.Default(ctx, custom)).To(Succeed())
			Expect(custom.Spec.Sandbox.Enabled).To(Equal(ptr.To(true)))

			v := &ManagedAgentCustomValidator{Client: k8sClient, Cache: k8sClient}
			declarative := minimalAgent(uniqueName("decl"), testNamespace)
			declarative.Spec.Sandbox.ClassName = as.Name
			Expect(d.Default(ctx, declarative)).To(Succeed())
			_, err := v.validateSandboxClass(ctx, declarative, nil)
			Expect(err).To(MatchError(ContainSubstring("a Declarative harness runs in kagent")))

			custom.Spec.Sandbox.ClassName, custom.Spec.Sandbox.Enabled = sub.Name, ptr.To(true)
			_, err = v.validateSandboxClass(ctx, custom, nil)
			Expect(err).To(MatchError(ContainSubstring("set sandbox.enabled: false")))
		})

		It("refuses a host-kernel class to a tenant that requires isolation", func() {
			class := sandboxClass(platformv1beta1.SandboxProviderAgentSandbox, platformv1beta1.SandboxIsolationHostKernel, true)
			ma := minimalAgent(uniqueName("iso"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: "ghcr.io/example/agent:1"}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), ClassName: class.Name}
			v := &ManagedAgentCustomValidator{Client: k8sClient, Cache: k8sClient}
			tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "regulated"},
				Spec: platformv1beta1.TenantSpec{IsolationMode: platformv1beta1.IsolationModeCluster}}
			_, err := v.validateSandboxClass(ctx, ma, tenant)
			Expect(err).To(MatchError(ContainSubstring("shares the host kernel")))
			_, err = v.validateSandboxClass(ctx, ma, nil)
			Expect(err).NotTo(HaveOccurred())
		})

		It("refuses sandbox.runtime or a shared warmPool beside a className (CEL)", func() {
			ma := minimalAgent(uniqueName("cel"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: "ghcr.io/example/agent:1"}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), ClassName: "whatever", Runtime: "kata"}
			Expect(k8sClient.Create(ctx, ma)).To(MatchError(ContainSubstring("leave sandbox.runtime at its default")))
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), ClassName: "whatever", WarmPool: "shared"}
			Expect(k8sClient.Create(ctx, ma)).To(MatchError(ContainSubstring("a shared warmPool runs its owner's runtime")))
		})
	})

	Context("spec.replicas", func() {
		It("warns where replicas change nothing: no runtime runs an agent as replicas", func() {
			ma := minimalAgent(uniqueName("replicas"), testNamespace)
			ma.Spec.Replicas = ptr.To(int32(3))
			v := &ManagedAgentCustomValidator{Client: k8sClient, Cache: k8sClient}
			Expect(v.replicasWarnings(ma)).To(ContainElement(ContainSubstring("kagent runs one instance per session")))

			ma.Spec.Sandbox.Enabled = ptr.To(true)
			Expect(v.replicasWarnings(ma)).To(ContainElement(ContainSubstring("a sandboxed agent runs one sandbox per agent")))
			ma.Spec.Replicas = ptr.To(int32(1))
			Expect(v.replicasWarnings(ma)).To(BeEmpty(), "one replica is what every runtime runs")
		})
	})

	Context("External harnesses", func() {
		external := func(name string) *platformv1beta1.ManagedAgent {
			return &platformv1beta1.ManagedAgent{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
				Spec: platformv1beta1.ManagedAgentSpec{Harness: platformv1beta1.HarnessSpec{
					Type: platformv1beta1.HarnessTypeExternal, External: &platformv1beta1.ExternalHarness{URL: "https://remote.partner.example/a2a/"},
				}},
			}
		}

		It("refuses an External agent where there is no gateway to front it", func() {
			err := k8sClient.Create(ctx, external(uniqueName("external-no-gateway")))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("reached only through the gateway"))
		})

		It("refuses an External agent with no url and no model: a model client needs a model", func() {
			v := &ManagedAgentCustomValidator{Client: k8sClient, Cache: k8sClient, GatewayEnabled: true}
			ma := external(uniqueName("external-model-client"))
			ma.Spec.Harness.External.URL = ""
			_, err := v.validate(ctx, ma)
			Expect(err).To(MatchError(ContainSubstring("a client of the platform's models only, and needs spec.model")))
			ma.Spec.Model = platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "mockllm"}
			warnings, err := v.validate(ctx, ma)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(ContainElement(ContainSubstring("guardrails (dlp, promptInjection) do not apply to its model calls")),
				"a model client has no requests or replies at the gateway: the warning says what guardrails do not cover")
			Expect(warnings).NotTo(ContainElement(ContainSubstring("to the agent's requests and replies")))
		})

		It("admits one with a gateway, says what the platform does not do for it, and holds it to its tenant's residency", func() {
			v := &ManagedAgentCustomValidator{Client: k8sClient, Cache: k8sClient, GatewayEnabled: true}
			ma := external(uniqueName("external"))
			ceiling := resource.MustParse("5")
			ma.Spec.Guardrails.CostCeilingUSD = &ceiling
			Expect((&ManagedAgentCustomDefaulter{Client: k8sClient}).Default(ctx, ma)).To(Succeed())
			Expect(ma.Spec.Sandbox.Enabled).To(BeNil(), "an External agent is never defaulted into a sandbox")
			warnings, err := v.validate(ctx, ma)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(ContainElements(ContainSubstring("guardrails apply at the gateway only"),
				ContainSubstring("costCeilingUSD: an External agent without spec.model")))

			tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("eu-tenant")}, Spec: platformv1beta1.TenantSpec{Residency: "EU"}}
			Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })
			ma.Spec.TenantRef = tenant.Name
			_, err = v.validate(ctx, ma)
			Expect(err).To(MatchError(ContainSubstring("declares no harness.external.residency")))
			ma.Spec.Harness.External.Residency = "US"
			_, err = v.validate(ctx, ma)
			Expect(err).To(MatchError(ContainSubstring("runs in US, which violates tenant residency")))
			ma.Spec.Harness.External.Residency = "EU"
			_, err = v.validate(ctx, ma)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("harness fields", func() {
		denied := func(ma *platformv1beta1.ManagedAgent, want string) {
			GinkgoHelper()
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred(), "%s should be refused", ma.Name)
			Expect(err.Error()).To(ContainSubstring(want))
		}

		It("refuses fields a harness type would silently drop, and names the platform owns", func() {
			ma := minimalAgent(uniqueName("decl-image"), testNamespace)
			ma.Spec.Harness.Image = testHarnessImage
			denied(ma, "do not apply to a Declarative harness")

			ma = minimalAgent(uniqueName("decl-env"), testNamespace)
			ma.Spec.Harness.Env = []platformv1beta1.HarnessEnvVar{{Name: "LOG_LEVEL", Value: "debug"}}
			denied(ma, "do not apply to a Declarative harness")

			ma = minimalAgent(uniqueName("catalog-image"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: "LangGraph", Image: testHarnessImage}
			denied(ma, "use type Custom to run your own image")

			for _, name := range []string{"AGENTIDP_MODEL_NAME", "TOOL_SEARCH_URL", "https_proxy", "NO_PROXY"} {
				ma = minimalAgent(uniqueName("reserved-env"), testNamespace)
				ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: testHarnessTypeCustom, Image: testHarnessImage,
					Env: []platformv1beta1.HarnessEnvVar{{Name: name, Value: "x"}}}
				denied(ma, "harness.env may not set a name the platform sets itself")
			}

			ma = minimalAgent(uniqueName("env-fieldref"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: testHarnessTypeCustom, Image: testHarnessImage,
				Env: []platformv1beta1.HarnessEnvVar{{Name: "NODE", ValueFrom: &platformv1beta1.HarnessEnvVarSource{}}}}
			denied(ma, "valueFrom names exactly one of secretKeyRef and configMapKeyRef")
		})

		It("refuses a Custom harness whose image is empty, not only absent (CEL)", func() {
			u := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": platformv1beta1.GroupVersion.String(),
				"kind":       "ManagedAgent",
				"metadata":   map[string]any{"name": uniqueName("custom-empty-image"), "namespace": testNamespace},
				"spec": map[string]any{
					"harness": map[string]any{"type": testHarnessTypeCustom, "image": ""},
					"model":   map[string]any{"backend": "ExternalAPI", "provider": testProviderAnthropic, "model": "claude-sonnet"},
				},
			}}
			err := k8sClient.Create(ctx, u)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("image is required when harness.type is Custom"))
		})

		It("admits a Custom harness's command, args and env from a literal, a Secret or a ConfigMap", func() {
			ma := minimalAgent(uniqueName("custom-container"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: testHarnessTypeCustom, Image: testHarnessImage,
				Command: []string{"/harness-echo"}, Args: []string{"--verbose"},
				Env: []platformv1beta1.HarnessEnvVar{
					{Name: "LOG_LEVEL", Value: "debug"},
					{Name: "API_TOKEN", ValueFrom: &platformv1beta1.HarnessEnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Key: "token"}}},
					{Name: "REGION", ValueFrom: &platformv1beta1.HarnessEnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "settings"}, Key: "region"}}},
				}}
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })
		})
	})

	Context("defaulting", func() {
		It("defaults guardrails.policyRef and stamps the injection label", func() {
			ma := minimalAgent(uniqueName("defaults"), testNamespace)
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })

			got := &platformv1beta1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), got)).To(Succeed())
			Expect(got.Spec.Guardrails.PolicyRef).To(Equal(defaultGuardrailPolicyName))
			Expect(got.Labels).To(HaveKeyWithValue(platformv1beta1.LabelInjectGuardian, "true"))
			Expect(got.Spec.Sandbox.WarmPool).To(BeEmpty(), "sandbox disabled: no warm pool default expected")
		})

		It("never defaults sandbox.warmPool: a catalog harness gets the per-agent pool too", func() {
			ma := minimalAgent(uniqueName("warmpool"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: "OpenHands"}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })

			got := &platformv1beta1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), got)).To(Succeed())
			Expect(got.Spec.Sandbox.WarmPool).To(BeEmpty())
		})

		It("refuses a shared warmPool when the spec needs per-agent wiring, and admits it with a warning otherwise", func() {
			ma := minimalAgent(uniqueName("sharedpool-guarded"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: testHarnessImage}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), WarmPool: defaultWarmPoolName}
			ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{DLP: "intutic"}
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cannot carry guardrails"))

			ma = minimalAgent(uniqueName("sharedpool-session"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: testHarnessImage}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), WarmPool: defaultWarmPoolName, Scope: platformv1beta1.SandboxScopeSession}
			err = k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("sandbox.scope=session"))

			ma = minimalAgent(uniqueName("sharedpool-workspace"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: testHarnessImage}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), WarmPool: defaultWarmPoolName,
				Workspace: &platformv1beta1.SandboxWorkspace{Size: resource.MustParse("1Gi")}}
			ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{DLP: "none", PromptInjection: "none"}
			err = k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("sandbox.workspace"), "a shared template mounts no volume")

			ma = minimalAgent(uniqueName("sharedpool-resources"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: testHarnessImage}
			ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{DLP: "none", PromptInjection: "none"}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), WarmPool: defaultWarmPoolName,
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}}}
			Expect(k8sClient.Create(ctx, ma)).To(MatchError(ContainSubstring("sandbox.resources")), "a shared template's size is fixed")
			ma.Spec.Sandbox.WarmPool, ma.Spec.Sandbox.Enabled = "", ptr.To(false)
			Expect(k8sClient.Create(ctx, ma)).To(MatchError(ContainSubstring("sandbox.resources sizes the agent's own sandbox")))

			// Suspend keeps an agent-scoped sandbox; a session sandbox ends with its session (CRD rule).
			ma = minimalAgent(uniqueName("suspend-session"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: testHarnessImage}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Scope: platformv1beta1.SandboxScopeSession,
				Hibernation: platformv1beta1.SandboxHibernationSuspend}
			err = k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("hibernation=Suspend or Snapshot applies to scope=agent"))
			ma.Spec.Sandbox.Hibernation = platformv1beta1.SandboxHibernationSnapshot
			err = k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("hibernation=Suspend or Snapshot applies to scope=agent"))

			// A shared pool's template is fixed, so what the agent names must be what it runs:
			// the pool's own image, and nothing the template cannot deliver.
			ensureSharedPool(testNamespace, defaultWarmPoolName, testHarnessImage)
			unguarded := platformv1beta1.GuardrailSpec{DLP: "none", PromptInjection: "none"}
			ma = minimalAgent(uniqueName("sharedpool-otherimage"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: "ghcr.io/example/mine:1"}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), WarmPool: defaultWarmPoolName}
			ma.Spec.Guardrails = unguarded
			err = k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not harness.image"), "a shared pool would run its own image, not this one")

			ma = minimalAgent(uniqueName("sharedpool-catalog"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: "LangGraph"}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), WarmPool: defaultWarmPoolName}
			ma.Spec.Guardrails = unguarded
			err = k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("runs its HarnessClass's"))

			ma = minimalAgent(uniqueName("sharedpool-sysmsg"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: testHarnessImage, SystemMessage: "Be brief."}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), WarmPool: defaultWarmPoolName}
			ma.Spec.Guardrails = unguarded
			err = k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("harness.systemMessage"))

			ma = minimalAgent(uniqueName("sharedpool-env"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: testHarnessImage,
				Env: []platformv1beta1.HarnessEnvVar{{Name: "LOG_LEVEL", Value: "debug"}}}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), WarmPool: defaultWarmPoolName}
			ma.Spec.Guardrails = unguarded
			err = k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("harness.command, args or env"))

			// The CRD defaults guardrails on, so a shared pool takes an explicit opt-out.
			ma = minimalAgent(uniqueName("sharedpool-plain"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: testHarnessImage}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), WarmPool: defaultWarmPoolName}
			ma.Spec.Guardrails = unguarded
			Expect(k8sClient.Create(ctx, ma)).To(Succeed(), "an agent naming the pool's own image, with guardrails off, may use the shared pool")
			DeferCleanup(func() { deleteAndWait(ma) })
		})

		It("leaves sandbox.warmPool empty for a Custom harness (its image can't share the shared pool)", func() {
			ma := minimalAgent(uniqueName("warmpool-custom"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: testHarnessTypeCustom, Image: testHarnessImage}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })

			got := &platformv1beta1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), got)).To(Succeed())
			Expect(got.Spec.Sandbox.WarmPool).To(BeEmpty(),
				"Custom harnesses fall back to the sandbox sub-reconciler's auto-created per-agent pool")
		})

		It("denies the agent that would exceed the tenant's quotas.maxAgents, counting through the tenant index", func() {
			tenantName := uniqueName("capped")
			tenant := &platformv1beta1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: tenantName},
				Spec:       platformv1beta1.TenantSpec{Quotas: platformv1beta1.TenantQuotas{MaxAgents: 1}},
			}
			Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(tenant) })

			first := minimalAgent(uniqueName("capped-a"), testNamespace)
			first.Spec.TenantRef = tenantName
			Expect(k8sClient.Create(ctx, first)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, first) })
			// An update to the one agent that exists never trips the cap (it is not "another").
			Eventually(func() error {
				live := &platformv1beta1.ManagedAgent{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(first), live); err != nil {
					return err
				}
				live.Spec.Harness.SystemMessage = "still one agent"
				return k8sClient.Update(ctx, live)
			}).Should(Succeed())

			second := minimalAgent(uniqueName("capped-b"), testNamespace)
			second.Spec.TenantRef = tenantName
			Eventually(func() string {
				err := k8sClient.Create(ctx, second)
				if err == nil {
					_ = k8sClient.Delete(ctx, second)
					return "admitted"
				}
				return err.Error()
			}).Should(ContainSubstring("quotas.maxAgents"), "the cached index needs a moment to see the first agent")
		})

		It("admits a kagent byo Harness only with a bridge-carrying, digest-pinned image, a command, MCP tools and room in its env", func() {
			const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
			byo := func(name string) *platformv1beta1.ManagedAgent {
				ma := minimalAgent(uniqueName(name), testNamespace)
				ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom,
					Image: "localhost:5001/harness-echo@" + digest, Command: []string{"/harness-echo"}}
				ma.Spec.Sandbox.Enabled = ptr.To(false) // the author's choice: not overwritten
				return ma
			}
			refused := func(ma *platformv1beta1.ManagedAgent, want string) {
				GinkgoHelper()
				err := k8sClient.Create(ctx, ma) // the suite's webhook runs with kagent.Default (v1alpha3)
				Expect(err).To(HaveOccurred(), "%s should be refused", ma.Name)
				Expect(err.Error()).To(ContainSubstring(want))
			}

			ok := byo("byo-custom")
			ok.Spec.Harness.Env = []platformv1beta1.HarnessEnvVar{{Name: "ECHO_DEBUG", Value: "1"}}
			Expect(k8sClient.Create(ctx, ok)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ok) })
			live := &platformv1beta1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ok), live)).To(Succeed())
			Expect(live.Spec.Sandbox.IsEnabled()).To(BeFalse())

			tagged := byo("byo-tag")
			tagged.Spec.Harness.Image = "localhost:5001/harness-echo:dev"
			refused(tagged, "a kagent byo Harness runs a digest-pinned image")

			noCommand := byo("byo-nocmd")
			noCommand.Spec.Harness.Command = nil
			refused(noCommand, "needs the harness's command")

			secret := byo("byo-secret")
			secret.Spec.Harness.Env = []platformv1beta1.HarnessEnvVar{{Name: "API_TOKEN", ValueFrom: &platformv1beta1.HarnessEnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "s"}, Key: "k"}}}}
			refused(secret, "takes literal values only")

			utcp := byo("byo-utcp")
			utcp.Spec.Tools = []platformv1beta1.ToolSpec{{Name: "billing", Kind: platformv1beta1.ToolKindUTCP, URL: "http://mock-utcp:8080/utcp"}}
			refused(utcp, "kind UTCP never reaches a kagent byo Harness")
			service := byo("byo-service")
			service.Spec.Tools = []platformv1beta1.ToolSpec{{Name: "search", Kind: "Service", URL: "http://mock-mcp:8080/mcp"}}
			refused(service, "kind Service never reaches a kagent byo Harness")

			crowded := byo("byo-env")
			for i := range kagentBYOEnvBudget {
				crowded.Spec.Harness.Env = append(crowded.Spec.Harness.Env, platformv1beta1.HarnessEnvVar{Name: fmt.Sprintf("V%d", i), Value: "x"})
			}
			refused(crowded, fmt.Sprintf("has room for %d environment variables of its own", kagentBYOEnvBudget))

			// A class harness runs this way only when its class says its image carries the bridge.
			langgraph := byo("byo-langgraph")
			langgraph.Spec.Harness = platformv1beta1.HarnessSpec{Type: "LangGraph"}
			refused(langgraph, "only when its HarnessClass says so")

			bridged := &platformv1beta1.HarnessClass{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("bridged")},
				Spec: platformv1beta1.HarnessClassSpec{
					Image:        platformv1beta1.HarnessClassImage{Repository: "localhost:5001/harness-langgraph", Digest: digest},
					Capabilities: platformv1beta1.HarnessClassCapabilities{KagentBYO: true},
					Defaults:     platformv1beta1.HarnessClassDefaults{Command: []string{"python3", "/app/main.py"}},
				},
			}
			Expect(k8sClient.Create(ctx, bridged)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, bridged) })
			classed := byo("byo-class")
			classed.Spec.Harness = platformv1beta1.HarnessSpec{Type: bridged.Name}
			Eventually(func() error { return k8sClient.Create(ctx, classed) }).Should(Succeed(), "the class, pinned and bridged, is admitted")
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, classed) })
		})

		It("defaults a Custom harness into agent-sandbox on kagent 1.0, and leaves it alone on kagent 0.10.x", func() {
			ma := minimalAgent(uniqueName("custom-v1"), testNamespace)
			ma.Spec.Harness.Type = platformv1beta1.HarnessTypeCustom
			ma.Spec.Harness.Image = "ghcr.io/intutic/harness-echo:dev"
			Expect(ma.Spec.Sandbox.Enabled).To(BeNil())
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
			live := &platformv1beta1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), live)).To(Succeed())
			Expect(live.Spec.Sandbox.IsEnabled()).To(BeTrue(), "Custom harnesses run in agent-sandbox on kagent 1.0")
			Expect(live.Spec.Sandbox.WarmPool).To(BeEmpty(), "a Custom image needs the per-agent pool, never the shared one")

			catalog := minimalAgent(uniqueName("catalog-v1"), testNamespace)
			catalog.Spec.Harness = platformv1beta1.HarnessSpec{Type: "LangGraph"}
			Expect(k8sClient.Create(ctx, catalog)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, catalog) })
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(catalog), live)).To(Succeed())
			Expect(live.Spec.Sandbox.IsEnabled()).To(BeTrue(), "catalog harnesses run in agent-sandbox on kagent 1.0 too")

		})

		It("infers tenantRef from the Workspace bound to the object's namespace", func() {
			ns := uniqueName("ns-tenant-infer")
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())

			tenantName := uniqueName("tenant")
			tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: tenantName}}
			Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(tenant) })

			ws := &platformv1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: "ws", Namespace: ns},
				Spec:       platformv1beta1.WorkspaceSpec{TenantRef: tenantName},
			}
			Expect(k8sClient.Create(ctx, ws)).To(Succeed())

			ma := minimalAgent(uniqueName("infer"), ns)
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())

			got := &platformv1beta1.ManagedAgent{}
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

		It("rejects the isolation modes the platform does not enforce, and a cluster mode with nowhere to go", func() {
			// vcluster was accepted for nine months and delivered a namespace; it is gone from the
			// enum. cluster (M23b) reserves FleetClusters by their spec.tenant, so it needs nothing
			// in the Tenant; a deprecated clusterSet still requires it.
			tenant := &platformv1beta1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("unenforced-vcluster")},
				Spec:       platformv1beta1.TenantSpec{IsolationMode: "vcluster"},
			}
			err := k8sClient.Create(ctx, tenant)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("isolationMode"))

			tenant = &platformv1beta1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("cluster-no-placement")},
				Spec:       platformv1beta1.TenantSpec{IsolationMode: platformv1beta1.IsolationModeCluster},
			}
			Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })

			tenant = &platformv1beta1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("placement-no-cluster")},
				Spec:       platformv1beta1.TenantSpec{Placement: &platformv1beta1.TenantPlacementSpec{ClusterSet: "tenant-x"}},
			}
			err = k8sClient.Create(ctx, tenant)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("only meaningful with isolationMode=cluster"))
		})

		It("allows runc sandboxes for a namespace-isolated tenant", func() {
			tenantName := uniqueName("soft-isolation-tenant")
			tenant := &platformv1beta1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: tenantName},
				Spec:       platformv1beta1.TenantSpec{IsolationMode: "namespace"},
			}
			Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(tenant) })

			ma := minimalAgent(uniqueName("runc-allowed"), testNamespace)
			ma.Spec.TenantRef = tenantName
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: testHarnessTypeCustom, Image: testHarnessImage}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Runtime: sandboxRuntimeRunc}

			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })
		})
	})

	Context("validation: ModelRoute/ProviderPolicy re-check (shared with the ModelRoute webhook)", func() {
		It("denies a ManagedAgent whose ModelRoute is denied by the LIVE ProviderPolicy state", func() {
			// A ModelRoute can only ever be created while it satisfies its ProviderPolicy
			// (the ModelRoute webhook enforces that at ModelRoute-creation time), so the
			// only way to exercise the ManagedAgent-side re-check is to narrow the policy
			// AFTER a valid ModelRoute already exists — proving the check reads live
			// policy state rather than trusting the ModelRoute's already-passed validation.
			pp := &platformv1beta1.ProviderPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("pp-route-check"), Namespace: testNamespace},
				Spec:       platformv1beta1.ProviderPolicySpec{AllowedProviders: []string{testProviderAnthropic, testProviderOpenAI}},
			}
			Expect(k8sClient.Create(ctx, pp)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(pp) })

			mr := &platformv1beta1.ModelRoute{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("mr-route-check"), Namespace: testNamespace},
				Spec:       platformv1beta1.ModelRouteSpec{Preference: []string{testProviderAnthropic}, ProviderPolicyRef: pp.Name},
			}
			Expect(k8sClient.Create(ctx, mr)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(mr) })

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
			tenant := &platformv1beta1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("resident-tenant")},
				Spec:       platformv1beta1.TenantSpec{Residency: residency},
			}
			Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(tenant) })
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
			DeferCleanup(func() { deleteAndWait(ma) })
		})

		It("denies when the ModelRoute's ProviderPolicy residency conflicts with the tenant's", func() {
			pp := &platformv1beta1.ProviderPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("pp-us-residency"), Namespace: testNamespace},
				Spec: platformv1beta1.ProviderPolicySpec{
					AllowedProviders: []string{testProviderOpenAI}, DataResidency: "US",
				},
			}
			Expect(k8sClient.Create(ctx, pp)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(pp) })
			mr := &platformv1beta1.ModelRoute{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("mr-us"), Namespace: testNamespace},
				Spec:       platformv1beta1.ModelRouteSpec{Preference: []string{testProviderOpenAI}, ProviderPolicyRef: pp.Name},
			}
			Expect(k8sClient.Create(ctx, mr)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(mr) })

			ma := minimalAgent(uniqueName("residency-conflict"), testNamespace)
			ma.Spec.TenantRef = residentTenant("eu")
			ma.Spec.Model.ModelRouteRef = mr.Name
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(`dataResidency "US" conflicts with tenant residency "eu"`))
		})
	})

	Context("validation: sandbox scope (M5b)", func() {
		It("refuses scope=session without sandbox.enabled, and admits it with", func() {
			// A Declarative harness: on kagent 1.0 the defaulter turns sandbox.enabled on for Custom
			// harnesses before validation runs, which would mask the rule this test is about.
			ma := minimalAgent(uniqueName("session-disabled"), testNamespace)
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Scope: platformv1beta1.SandboxScopeSession}
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("sandbox.scope=session requires sandbox.enabled=true"))

			ma = minimalAgent(uniqueName("session-enabled"), testNamespace)
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: "ghcr.io/intutic/harness-echo:dev"}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Scope: platformv1beta1.SandboxScopeSession}
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })
			Expect(ma.Spec.Sandbox.WarmPool).To(BeEmpty(), "a Custom harness keeps the per-agent pool: sessions inherit guardian and tools")
		})
	})

	Context("validation: cluster isolation (M23b)", func() {
		isolatedTenant := func() *platformv1beta1.Tenant {
			name := uniqueName("acme")
			tenant := &platformv1beta1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: platformv1beta1.TenantSpec{
					IsolationMode: platformv1beta1.IsolationModeCluster,
					Placement:     &platformv1beta1.TenantPlacementSpec{ClusterSet: "tenant-" + name},
				},
			}
			Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(tenant) })
			return tenant
		}
		agentOf := func(tenant *platformv1beta1.Tenant, placement *platformv1beta1.PlacementSpec) *platformv1beta1.ManagedAgent {
			ma := minimalAgent(uniqueName("isolated"), testNamespace)
			ma.Spec.TenantRef = tenant.Name
			ma.Spec.Placement = placement
			return ma
		}

		It("denies an agent of a cluster-isolated tenant that is not placed", func() {
			tenant := isolatedTenant()
			err := k8sClient.Create(ctx, agentOf(tenant, nil))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("isolationMode=cluster"))
			Expect(err.Error()).To(ContainSubstring("set spec.placement"))
		})

		It("denies placing it anywhere but the reserved ClusterSet, and allows the reserved one", func() {
			tenant := isolatedTenant()
			err := k8sClient.Create(ctx, agentOf(tenant, &platformv1beta1.PlacementSpec{ClusterSet: "agentidp-fleet"}))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(`is isolated to ClusterSet "tenant-` + tenant.Name + `"`))

			ma := agentOf(tenant, &platformv1beta1.PlacementSpec{ClusterSet: "tenant-" + tenant.Name})
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })
		})

		It("denies runc sandboxes for a cluster-isolated tenant (the dormant branch is live again)", func() {
			tenant := isolatedTenant()
			ma := agentOf(tenant, &platformv1beta1.PlacementSpec{ClusterSet: "tenant-" + tenant.Name})
			ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: testHarnessTypeCustom, Image: testHarnessImage}
			ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Runtime: "runc"}
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("sandbox.runtime=runc is not permitted"))
		})

		It("keeps every other tenant off the reserved ClusterSet, and the tenant claim out of anyone's hands", func() {
			reserved := isolatedTenant()
			other := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("shared")}}
			Expect(k8sClient.Create(ctx, other)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(other) })

			err := k8sClient.Create(ctx, agentOf(other, &platformv1beta1.PlacementSpec{ClusterSet: "tenant-" + reserved.Name}))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(`is reserved for tenant "` + reserved.Name + `"`))

			err = k8sClient.Create(ctx, agentOf(other, &platformv1beta1.PlacementSpec{ClusterSet: "agentidp-fleet",
				RequiredClaims: []platformv1beta1.PlacementClaim{{Name: "tenant.agentidp.io", Values: []string{reserved.Name}}}}))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("tenant.agentidp.io is platform-owned"))

			ma := agentOf(other, &platformv1beta1.PlacementSpec{ClusterSet: "agentidp-fleet"})
			Expect(k8sClient.Create(ctx, ma)).To(Succeed(), "the shared fleet stays open to everyone else")
			DeferCleanup(func() { deleteAndWait(ma) })
		})

		It("admits the tenant's agent without placement on a cluster that claims to be reserved for it", func() {
			// This is what the hub's propagated copy looks like arriving on a spoke that runs the
			// full chart, webhooks included: no spec.placement, a cluster-isolated tenant — and
			// the cluster's own tenant.agentidp.io ClusterClaim saying it is the right place.
			tenant := isolatedTenant()
			claim := &unstructured.Unstructured{}
			claim.SetGroupVersionKind(fleet.ClusterClaimGVK)
			claim.SetName(fleet.TenantClaim)
			Expect(unstructured.SetNestedField(claim.Object, "someone-else", "spec", "value")).To(Succeed())
			Expect(k8sClient.Create(ctx, claim)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(claim) })

			err := k8sClient.Create(ctx, agentOf(tenant, nil))
			Expect(err).To(HaveOccurred(), "a cluster reserved for a different tenant is still the wrong place")
			Expect(err.Error()).To(ContainSubstring("isolationMode=cluster"))

			Expect(unstructured.SetNestedField(claim.Object, tenant.Name, "spec", "value")).To(Succeed())
			Expect(k8sClient.Update(ctx, claim)).To(Succeed())
			ma := agentOf(tenant, nil)
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })
		})
	})

	Context("validation: fleet placement residency (M23)", func() {
		placedAgent := func(residency string, claimValues ...string) *platformv1beta1.ManagedAgent {
			tenant := &platformv1beta1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("placed-tenant")},
				Spec:       platformv1beta1.TenantSpec{Residency: residency},
			}
			Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(tenant) })
			ma := minimalAgent(uniqueName("placed"), testNamespace)
			ma.Spec.TenantRef = tenant.Name
			ma.Spec.Model.Provider = "mistral"
			ma.Spec.Placement = &platformv1beta1.PlacementSpec{ClusterSet: "agentidp-fleet"}
			if len(claimValues) > 0 {
				ma.Spec.Placement.RequiredClaims = []platformv1beta1.PlacementClaim{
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

		It("denies a clusterSelector jurisdiction that contradicts the tenant's residency, and the old fields beside it", func() {
			ma := placedAgent("eu")
			ma.Spec.Placement = &platformv1beta1.PlacementSpec{ClusterSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: platformv1beta1.FleetLabelJurisdiction, Operator: metav1.LabelSelectorOpIn, Values: []string{"EU", "US"}}},
			}}
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("placement requires fleet.agentidp.io/jurisdiction=US, but residency confines this agent to jurisdiction EU"))

			ma = placedAgent("eu")
			ma.Spec.Placement.ClusterSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "gold"}}
			err = k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("clusterSelector replaces clusterSet and requiredClaims"))
		})

		It("denies a placement requiring a jurisdiction the agent's provider policy denies", func() {
			pp := &platformv1beta1.ProviderPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("pp-denied"), Namespace: testNamespace},
				Spec:       platformv1beta1.ProviderPolicySpec{AllowedProviders: []string{"mistral"}, DeniedJurisdictions: []string{"PRC"}},
			}
			Expect(k8sClient.Create(ctx, pp)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(pp) })
			mr := &platformv1beta1.ModelRoute{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("mr-denied"), Namespace: testNamespace},
				Spec:       platformv1beta1.ModelRouteSpec{Preference: []string{"mistral"}, ProviderPolicyRef: pp.Name},
			}
			Expect(k8sClient.Create(ctx, mr)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(mr) })

			ma := placedAgent("")
			ma.Spec.Model.ModelRouteRef = mr.Name
			ma.Spec.Placement = &platformv1beta1.PlacementSpec{ClusterSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{platformv1beta1.FleetLabelJurisdiction: "prc"},
			}}
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("placement requires fleet.agentidp.io/jurisdiction=prc, which the agent's provider policy denies"))

			ma.Spec.Placement.ClusterSelector.MatchLabels[platformv1beta1.FleetLabelJurisdiction] = "EU"
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })
		})

		It("admits a clusterSelector placement without warnings, and warns on the deprecated fields", func() {
			ma := placedAgent("eu", "EU")
			warnings, err := (&ManagedAgentCustomValidator{Client: k8sClient}).ValidateCreate(ctx, ma)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(ContainElement(ContainSubstring("placement.clusterSet is deprecated")))
			Expect(warnings).To(ContainElement(ContainSubstring("placement.requiredClaims is deprecated")))

			ma = placedAgent("eu")
			ma.Spec.Placement = &platformv1beta1.PlacementSpec{ClusterSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{platformv1beta1.FleetLabelJurisdiction: "eu"},
			}}
			warnings, err = (&ManagedAgentCustomValidator{Client: k8sClient}).ValidateCreate(ctx, ma)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).NotTo(ContainElement(ContainSubstring("deprecated")))
		})

		It("warns, without denying, while no FleetCluster qualifies, and stops once one does", func() {
			ma := placedAgent("eu")
			ma.Spec.Placement = &platformv1beta1.PlacementSpec{ClusterSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"m23-preview": uniqueName("tier")},
			}}
			validator := &ManagedAgentCustomValidator{Client: k8sClient}
			warnings, err := validator.ValidateCreate(ctx, ma)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(ContainElement(ContainSubstring("no FleetCluster currently qualifies for this placement")))

			fc := &platformv1beta1.FleetCluster{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("preview-spoke")},
				Spec: platformv1beta1.FleetClusterSpec{
					Backend:      platformv1beta1.FleetClusterBackend{OCM: &platformv1beta1.FleetClusterOCM{ManagedCluster: "preview"}},
					Jurisdiction: "EU",
					Labels:       ma.Spec.Placement.ClusterSelector.MatchLabels,
				},
			}
			Expect(k8sClient.Create(ctx, fc)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(fc) })
			fc.Status.Conditions = []metav1.Condition{{Type: platformv1beta1.ConditionReady, Status: metav1.ConditionTrue,
				Reason: "Test", LastTransitionTime: metav1.Now()}}
			Expect(k8sClient.Status().Update(ctx, fc)).To(Succeed())

			warnings, err = validator.ValidateCreate(ctx, ma)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).NotTo(ContainElement(ContainSubstring("no FleetCluster currently qualifies")))
		})

		It("allows a matching jurisdiction claim, in any case", func() {
			ma := placedAgent("EU", "eu")
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })
		})

		It("allows any claim when the tenant has no residency", func() {
			ma := placedAgent("", "US")
			ma.Spec.Model.Provider = testProviderOpenAI
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })
		})
	})

	Context("validation: dangling tools[].toolBindingRef (M13)", func() {
		It("denies creation when a tool's toolBindingRef does not resolve", func() {
			ma := minimalAgent(uniqueName("dangling-toolbinding"), testNamespace)
			ma.Spec.Tools = []platformv1beta1.ToolSpec{
				{Name: "some-tool", Kind: "RemoteMCPServer", ToolBindingRef: "does-not-exist"},
			}
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("toolBindingRef"))
		})

		It("allows creation when a tool's toolBindingRef resolves", func() {
			tb := &platformv1beta1.ToolBinding{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("real-toolbinding"), Namespace: testNamespace},
				Spec: platformv1beta1.ToolBindingSpec{
					AgentRef: "irrelevant-for-this-check",
					ToolRef:  platformv1beta1.ToolBindingToolRef{Kind: "RemoteMCPServer", Name: "some-server"},
				},
			}
			Expect(k8sClient.Create(ctx, tb)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(tb) })

			ma := minimalAgent(uniqueName("resolved-toolbinding"), testNamespace)
			ma.Spec.Tools = []platformv1beta1.ToolSpec{
				{Name: "some-tool", Kind: "RemoteMCPServer", ToolBindingRef: tb.Name},
			}
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })
		})

		It("denies a dangling spec.pipelineBindingRef and allows one that resolves (M19b)", func() {
			ma := minimalAgent(uniqueName("dangling-pipelinebinding"), testNamespace)
			ma.Spec.PipelineBindingRef = "does-not-exist"
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("pipelineBindingRef"))

			pb := &platformv1beta1.PipelineBinding{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("real-pipelinebinding"), Namespace: testNamespace},
				Spec:       platformv1beta1.PipelineBindingSpec{Trigger: "reconciler"},
			}
			Expect(k8sClient.Create(ctx, pb)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(pb) })
			ma = minimalAgent(uniqueName("resolved-pipelinebinding"), testNamespace)
			ma.Spec.PipelineBindingRef = pb.Name
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })
		})

		It("denies a UTCP tool on a Declarative agent, whose kagent harness speaks MCP only (M13b)", func() {
			ma := minimalAgent(uniqueName("declarative-utcp"), testNamespace)
			ma.Spec.Tools = []platformv1beta1.ToolSpec{{Name: "echo-provider", Kind: platformv1beta1.ToolKindUTCP, URL: "http://mock-utcp:8080/utcp"}}
			err := k8sClient.Create(ctx, ma)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("speaks MCP only"))

			custom := minimalAgent(uniqueName("custom-utcp"), testNamespace)
			custom.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: testHarnessImage}
			custom.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
			custom.Spec.Tools = []platformv1beta1.ToolSpec{{Name: "echo-provider", Kind: platformv1beta1.ToolKindUTCP, URL: "http://mock-utcp:8080/utcp"}}
			Expect(k8sClient.Create(ctx, custom)).To(Succeed(), "a Custom harness reads the manual itself")
			DeferCleanup(func() { deleteAndWait(custom) })
		})

		It("allows creation when no tool has a toolBindingRef", func() {
			ma := minimalAgent(uniqueName("no-toolbindingref"), testNamespace)
			ma.Spec.Tools = []platformv1beta1.ToolSpec{
				{Name: "public-tool", Kind: "Service", URL: "http://public-tool.default.svc:9090"},
			}
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())
			DeferCleanup(func() { deleteAndWait(ma) })
		})

		It("never blocks finalizer removal on a deleting object, even if its toolBindingRef target is gone", func() {
			// Regression test for a real deadlock found live (kind, Aug 2026): finalizer
			// removal is itself an Update, so without this exemption it re-runs
			// validateToolBindingRefs against a now-deleted ToolBinding and denies
			// forever — the object never leaves Terminating.
			tb := &platformv1beta1.ToolBinding{
				ObjectMeta: metav1.ObjectMeta{Name: uniqueName("doomed-toolbinding"), Namespace: testNamespace},
				Spec: platformv1beta1.ToolBindingSpec{
					AgentRef: "irrelevant-for-this-check",
					ToolRef:  platformv1beta1.ToolBindingToolRef{Kind: "RemoteMCPServer", Name: "some-server"},
				},
			}
			Expect(k8sClient.Create(ctx, tb)).To(Succeed())

			ma := minimalAgent(uniqueName("finalizer-deadlock"), testNamespace)
			ma.Spec.Tools = []platformv1beta1.ToolSpec{
				{Name: "some-tool", Kind: "RemoteMCPServer", ToolBindingRef: tb.Name},
			}
			Expect(k8sClient.Create(ctx, ma)).To(Succeed())

			// Simulate what ManagedAgentReconciler does on first pass: add the cleanup
			// finalizer, itself an Update subject to this same validator.
			ma.Finalizers = append(ma.Finalizers, platformv1beta1.Finalizer)
			Expect(k8sClient.Update(ctx, ma)).To(Succeed())

			// Delete the ToolBinding out from under the ManagedAgent's still-live spec ref.
			Expect(k8sClient.Delete(ctx, tb)).To(Succeed())

			// Delete the ManagedAgent — with a finalizer present, this only stamps
			// deletionTimestamp; it does not remove the object yet.
			Expect(k8sClient.Delete(ctx, ma)).To(Succeed())

			got := &platformv1beta1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), got)).To(Succeed())
			Expect(got.DeletionTimestamp).NotTo(BeNil())

			// The critical assertion: removing the finalizer must succeed even though
			// spec.tools[].toolBindingRef no longer resolves — this is the exact update
			// that deadlocked live before the DeletionTimestamp exemption was added.
			got.Finalizers = nil
			Expect(k8sClient.Update(ctx, got)).To(Succeed())

			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), &platformv1beta1.ManagedAgent{})
			}).ShouldNot(Succeed(), "object should be fully deleted once its last finalizer clears")
		})
	})
})

// defaultWarmPoolName is the shared pool hack/kind/bootstrap.sh and the chart provision;
// these tests use it as "a shared pool" the webhook must refuse to combine with per-agent
// features.
const defaultWarmPoolName = "pool-standard"

// ensureSharedPool creates a shared warm pool named name in ns whose template runs image, the
// shape the chart's pool-standard has, so the webhook's pool lookup has something to read.
func ensureSharedPool(ns, name, image string) {
	template := &unstructured.Unstructured{}
	template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
	template.SetNamespace(ns)
	template.SetName(name + "-template")
	Expect(unstructured.SetNestedSlice(template.Object, []any{map[string]any{"name": "harness", "image": image}},
		"spec", "podTemplate", "spec", "containers")).To(Succeed())
	if err := k8sClient.Create(ctx, template); err != nil {
		Expect(client.IgnoreAlreadyExists(err)).To(Succeed())
	}
	pool := &unstructured.Unstructured{}
	pool.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
	pool.SetNamespace(ns)
	pool.SetName(name)
	Expect(unstructured.SetNestedField(pool.Object, int64(0), "spec", "replicas")).To(Succeed())
	Expect(unstructured.SetNestedField(pool.Object, name+"-template", "spec", "sandboxTemplateRef", "name")).To(Succeed())
	if err := k8sClient.Create(ctx, pool); err != nil {
		Expect(client.IgnoreAlreadyExists(err)).To(Succeed())
	}
}
