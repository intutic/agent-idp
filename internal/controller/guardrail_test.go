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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/sandbox"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const testGuardrailPolicyName = "default-guardrails"

// testGuardrailsRequestedDLP is a non-"none" GuardrailSpec.DLP value. Tests below construct
// ManagedAgent objects as plain Go structs rather than via k8sClient.Create, so they bypass
// the CRD structural-schema default (DLP defaults to "intutic") and must set it explicitly
// to exercise the "guardrails requested" path.
const testGuardrailsRequestedDLP = "intutic"

var _ = Describe("GuardrailReconciler", func() {
	var (
		r    *GuardrailReconciler
		keys *map[string]string
	)

	BeforeEach(func() {
		// A LiteLLM to hold keys for: without one the facet reports GuardianUnavailable before
		// it looks at any policy (see the first spec).
		srv, k := fakeLiteLLMKeyServer()
		DeferCleanup(srv.Close)
		keys = k
		r = &GuardrailReconciler{Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			LiteLLM: litellm.NewClient(srv.URL, "sk-test", nil), LiteLLMBaseURL: srv.URL + "/v1"}
	})

	newTestAgent := func(name string) *platformv1beta1.ManagedAgent {
		return &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ManagedAgentSpec{
				Harness: platformv1beta1.HarnessSpec{
					Type:  platformv1beta1.HarnessTypeCustom,
					Image: testHarnessEchoImage,
				},
				Model: platformv1beta1.ModelSpec{
					Backend:  platformv1beta1.ModelBackendExternalAPI,
					Provider: testProviderAnthropic,
					Model:    testModelName,
				},
			},
		}
	}

	It("reports NotRequested when both DLP and prompt-injection are disabled", func() {
		ma := newTestAgent("guardrail-disabled-" + randSuffix())
		ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{DLP: guardrailDisabledValue, PromptInjection: guardrailDisabledValue}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("GuardrailsDisabled"))
	})

	newPolicy := func() *platformv1beta1.GuardrailPolicy {
		gp := &platformv1beta1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "guardrails-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.GuardrailPolicySpec{DLP: platformv1beta1.GuardrailDLPSpec{Secrets: ptr.To(true)}},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gp) })
		return gp
	}

	It("reports False/GuardianUnavailable without a LiteLLM: nothing can hold a credential, so nothing guards", func() {
		ma := newTestAgent("guardrail-nolitellm-" + randSuffix())
		ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{PolicyRef: testGuardrailPolicyName, DLP: testGuardrailsRequestedDLP}

		outcome, err := (&GuardrailReconciler{Client: k8sClient}).Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("GuardianUnavailable"))
	})

	It("runs a per-agent guardian Deployment for the kagent-routed path and reports it Ready once a replica is available", func() {
		gp := newPolicy()
		ma := newTestAgent("guardrail-kagent-" + randSuffix())
		ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{PolicyRef: gp.Name, DLP: testGuardrailsRequestedDLP}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("GuardianDeploymentNotReady"), "envtest runs no Deployment controller")

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ma.Name + "-guardian"}, dep)).To(Succeed())
		Expect(dep.OwnerReferences).To(HaveLen(1))
		Expect(dep.Spec.Template.Labels).To(HaveKeyWithValue(platformv1beta1.LabelGuardian, "true"))
		Expect(dep.Spec.Template.Labels).To(HaveKeyWithValue(platformv1beta1.LabelInjectGuardian, "true"), "the approvals API admits it like a sidecar")
		Expect(dep.Spec.Template.Spec.Containers).To(HaveLen(1))
		c := dep.Spec.Template.Spec.Containers[0]
		Expect(c.Name).To(Equal(intuticshim.SidecarContainerName))
		Expect(c.RestartPolicy).To(BeNil(), "a sidecar restart policy is not valid on a plain container")
		Expect(c.Env).To(ContainElement(HaveField("Name", "GUARDIAN_UPSTREAM_BASE_URL")))
		Expect(c.Env).To(ContainElement(SatisfyAll(HaveField("Name", "GUARDIAN_UPSTREAM_API_KEY"),
			HaveField("ValueFrom.SecretKeyRef.Name", litellm.KeyAlias(ma.Namespace, ma.Name)))))
		Expect(*keys).To(HaveKey(litellm.KeyAlias(ma.Namespace, ma.Name)), "the guardian holds the agent's LiteLLM key")

		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ma.Name + "-guardian"}, svc)).To(Succeed())
		Expect(svc.Spec.Ports[0].Port).To(BeEquivalentTo(intuticshim.SidecarPort))
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: "agentidp-guardian-" + ma.Name}, np)).To(Succeed())
		Expect(np.Spec.Ingress[0].From).To(HaveLen(3), "own namespace, Substrate's egress gateway namespace, kagent's")
		Expect(np.Spec.Ingress[0].From[1].NamespaceSelector.MatchLabels).To(HaveKeyWithValue("kubernetes.io/metadata.name", "ate-system"))
		placeholder := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ma.Name + "-guardian-placeholder"}, placeholder)).To(Succeed())
		Expect(string(placeholder.Data[kagent.APIKeySecretKey])).To(Equal(guardianPlaceholderValue))

		By("a replica becomes available → Ready")
		dep.Status.AvailableReplicas, dep.Status.Replicas, dep.Status.ReadyReplicas = 1, 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("GuardianDeploymentReady"))

		By("the agent becoming sandboxed removes the Deployment shape")
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("SidecarMissing"))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), dep)).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(svc), svc)).NotTo(Succeed())
	})

	It("reports False/SharedPoolUnguarded for a sandboxed agent claiming from a shared warm pool", func() {
		gp := newPolicy()
		ma := newTestAgent("guardrail-sharedpool-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), WarmPool: testWarmPoolName}
		ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{PolicyRef: gp.Name, DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("SharedPoolUnguarded"))
	})

	It("reports False when the referenced GuardrailPolicy doesn't exist", func() {
		ma := newTestAgent("guardrail-notfound-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{PolicyRef: "does-not-exist-" + randSuffix(), DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("PolicyNotFound"))
	})

	It("reports False/ProviderNotRegistered when the policy names an unregistered provider", func() {
		policyName := "unregistered-provider-" + randSuffix()
		gp := &platformv1beta1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.GuardrailPolicySpec{Provider: "nemo", DLP: platformv1beta1.GuardrailDLPSpec{Secrets: ptr.To(true)}},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gp) })

		ma := newTestAgent("guardrail-unregistered-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{PolicyRef: policyName, DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("ProviderNotRegistered"))
	})

	It("reports False/UnsupportedField when dlp.pii is requested against the intutic provider", func() {
		policyName := "pii-unsupported-" + randSuffix()
		gp := &platformv1beta1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.GuardrailPolicySpec{
				Provider: "intutic",
				DLP:      platformv1beta1.GuardrailDLPSpec{Secrets: ptr.To(true), PII: true},
			},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gp) })

		ma := newTestAgent("guardrail-pii-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{PolicyRef: policyName, DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("UnsupportedField"))
		Expect(outcome.Message).To(ContainSubstring("dlp.pii"))
	})

	It("reports False/UnsupportedField when promptInjection is requested against the intutic provider", func() {
		policyName := "promptinjection-unsupported-" + randSuffix()
		gp := &platformv1beta1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.GuardrailPolicySpec{
				Provider:        "intutic",
				DLP:             platformv1beta1.GuardrailDLPSpec{Secrets: ptr.To(true)},
				PromptInjection: platformv1beta1.GuardrailPromptInjectionSpec{Enabled: true},
			},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gp) })

		ma := newTestAgent("guardrail-promptinjection-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{PolicyRef: policyName, DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("UnsupportedField"))
		Expect(outcome.Message).To(ContainSubstring("promptInjection"))
	})

	It("runs an egress gateway pod for a sandboxed agent whose policy asks for egress, and routes the harness through it", func() {
		gp := newPolicy()
		gp.Spec.Egress = platformv1beta1.GuardrailEgressSpec{Allow: []string{"api.example.com"}}
		Expect(k8sClient.Update(ctx, gp)).To(Succeed())
		ma := newTestAgent("guardrail-egress-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{PolicyRef: gp.Name, DLP: testGuardrailsRequestedDLP}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("EgressGatewayNotReady"), "not UnsupportedField any more; the gateway pod has no replica in envtest")

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ma.Name + "-guardian"}, dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.Containers).To(HaveLen(1), "the model leg is the sidecar; only the egress gateway runs here")
		Expect(dep.Spec.Template.Spec.Containers[0].Name).To(Equal(intuticshim.EgressContainerName))
		Expect(dep.Spec.Template.Spec.Containers[0].Args).To(ContainElement("-mode=egress-gateway"))
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: "agentidp-guardian-" + ma.Name}, np)).To(Succeed())
		Expect(np.Spec.Egress[len(np.Spec.Egress)-1].To[0].IPBlock).NotTo(BeNil(), "the gateway pod is the one door to the internet")

		By("the sandbox facet gives the harness HTTPS_PROXY pointing at the gateway")
		sb := &SandboxReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			LiteLLM: r.LiteLLM, LiteLLMBaseURL: r.LiteLLMBaseURL}
		_, err = sb.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		template := &unstructured.Unstructured{}
		template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.TemplateName(ma)}, template)).To(Succeed())
		containers, _, _ := unstructured.NestedSlice(template.Object, "spec", "podTemplate", "spec", "containers")
		env, _, _ := unstructured.NestedSlice(containers[0].(map[string]any), "env")
		Expect(env).To(ContainElement(HaveKeyWithValue("name", "HTTPS_PROXY")))
		Expect(env).To(ContainElement(HaveKeyWithValue("value", GuardianEgressURL(ma))))

		By("once the gateway has a replica the condition reports the sidecar")
		dep.Status.AvailableReplicas, dep.Status.Replicas, dep.Status.ReadyReplicas = 1, 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("SidecarInjected"))
	})

	It("adds the egress gateway container to a kagent-routed agent's guardian Deployment when its policy asks for egress", func() {
		gp := newPolicy()
		gp.Spec.Egress = platformv1beta1.GuardrailEgressSpec{DefaultPolicy: "allow"}
		Expect(k8sClient.Update(ctx, gp)).To(Succeed())
		ma := newTestAgent("guardrail-routed-egress-" + randSuffix())
		ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{PolicyRef: gp.Name, DLP: testGuardrailsRequestedDLP}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ma.Name + "-guardian"}, dep)).To(Succeed())
		names := make([]string, 0, len(dep.Spec.Template.Spec.Containers))
		for _, c := range dep.Spec.Template.Spec.Containers {
			names = append(names, c.Name)
		}
		Expect(names).To(ConsistOf(intuticshim.SidecarContainerName, intuticshim.EgressContainerName))
	})

	It("enforces dlp.pii once the chart hands the operator Presidio endpoints", func() {
		gp := newPolicy()
		gp.Spec.DLP.PII = true
		Expect(k8sClient.Update(ctx, gp)).To(Succeed())
		ma := newTestAgent("guardrail-pii-defaults-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{PolicyRef: gp.Name, DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("UnsupportedField"), "no Presidio anywhere")

		r.Defaults = intuticshim.Defaults{PresidioAnalyzerURL: "http://analyzer:3000", PresidioAnonymizerURL: "http://anonymizer:3000"}
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("SidecarMissing"), "enforceable through the chart's Presidio")
	})

	It("reports the sidecar's presence in the agent's own SandboxTemplate, never a resolved policy alone", func() {
		gp := newPolicy()
		ma := newTestAgent("guardrail-resolved-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		ma.Spec.Guardrails = platformv1beta1.GuardrailSpec{PolicyRef: gp.Name, DLP: testGuardrailsRequestedDLP}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("SidecarMissing"), "no template yet")

		By("the sandbox facet renders the template with the guardian container")
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		sb := &SandboxReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			LiteLLM: r.LiteLLM, LiteLLMBaseURL: r.LiteLLMBaseURL}
		_, err = sb.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())

		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("SidecarInjected"))
	})
})
