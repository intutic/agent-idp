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
	"crypto/x509"
	"encoding/pem"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/modelvendor"
	"github.com/intutic/agent-idp/pkg/sandbox"
)

var _ = Describe("a vendor-hosted model (model.backend Vendor)", func() {
	var (
		r    *GuardrailReconciler
		keys *map[string]string
	)

	BeforeEach(func() {
		srv, k := fakeLiteLLMKeyServer()
		DeferCleanup(srv.Close)
		keys = k
		// The test namespace stands in for the operator's, where the endpoints ConfigMap lives.
		r = &GuardrailReconciler{Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			LiteLLM: litellm.NewClient(srv.URL, "sk-test", nil), LiteLLMBaseURL: srv.URL + "/v1", SystemNamespace: testDefaultNamespace}
	})

	vendorAgent := func(withCredential bool) *platformv1beta1.ManagedAgent {
		name := "vendor-" + randSuffix()
		gp := &platformv1beta1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-policy", Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.GuardrailPolicySpec{DLP: platformv1beta1.GuardrailDLPSpec{Secrets: ptr.To(true)}},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gp) })
		if withCredential {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-key", Namespace: testDefaultNamespace},
				StringData: map[string]string{"api-key": "sk-ant-real"}}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, secret) })
		}
		ma := &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ManagedAgentSpec{
				Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: testHarnessEchoImage},
				Model: platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendVendor, Model: "claude-sonnet-5",
					Vendor: &platformv1beta1.ModelVendorSpec{Name: "anthropic",
						CredentialSecretRef: platformv1beta1.SecretKeyRef{Name: name + "-key", Key: "api-key"}}},
				Sandbox:    platformv1beta1.SandboxSpec{Enabled: ptr.To(true)},
				Guardrails: platformv1beta1.GuardrailSpec{PolicyRef: gp.Name},
			},
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		return ma
	}

	It("runs the egress gateway alone, with the agent's CA and the vendor's key, and no router key", func() {
		ma := vendorAgent(true)
		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("EgressGatewayNotReady"), "envtest runs no replica")
		Expect(*keys).NotTo(HaveKey(litellm.KeyAlias(ma.Namespace, ma.Name)), "the vendor's key is the gateway's; no router key is minted")

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ma.Name + "-guardian"}, dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.Containers).To(HaveLen(1))
		gw := dep.Spec.Template.Spec.Containers[0]
		Expect(gw.Name).To(Equal(intuticshim.EgressContainerName))
		Expect(gw.Args).To(ContainElements("-egress-ca-cert=/etc/guardian-egress-ca/tls.crt", "-egress-ca-key=/etc/guardian-egress-ca/tls.key",
			"-vendor-credential=/etc/guardian-vendor/credential"))
		Expect(gw.Env).To(ContainElement(corev1.EnvVar{Name: "GUARDIAN_AGENT_NAME", Value: ma.Name}))
		var credential *corev1.Volume
		for i, v := range dep.Spec.Template.Spec.Volumes {
			if v.Secret != nil && v.Secret.SecretName == ma.Name+"-key" {
				credential = &dep.Spec.Template.Spec.Volumes[i]
			}
		}
		Expect(credential).NotTo(BeNil())
		Expect(credential.Secret.Items).To(Equal([]corev1.KeyToPath{{Key: "api-key", Path: intuticshim.VendorCredentialFile}}))

		By("the CA is constrained to the vendor's hosts, and the sandbox gets its certificate only")
		caSecret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: egressCASecretName(ma)}, caSecret)).To(Succeed())
		Expect(caSecret.Type).To(Equal(corev1.SecretTypeTLS))
		block, _ := pem.Decode(caSecret.Data[corev1.TLSCertKey])
		ca, err := x509.ParseCertificate(block.Bytes)
		Expect(err).NotTo(HaveOccurred())
		Expect(ca.PermittedDNSDomains).To(Equal([]string{"api.anthropic.com"}))
		certCM := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: egressCACertConfigMapName(ma)}, certCM)).To(Succeed())
		Expect(certCM.Data[egressCACertKey]).To(Equal(string(caSecret.Data[corev1.TLSCertKey])))

		By("the gateway's config names the vendor and allows its hosts")
		cfgCM := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: guardianConfigMapName(ma)}, cfgCM)).To(Succeed())
		cfg, err := intuticshim.UnmarshalConfig([]byte(cfgCM.Data[intuticshim.ConfigFileName]))
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Vendor).NotTo(BeNil())
		Expect(cfg.Vendor.Hosts).To(Equal([]string{"api.anthropic.com"}))
		Expect(cfg.Egress.Allow).To(ContainElement("api.anthropic.com"))

		By("a second pass keeps the CA it minted")
		_, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		again := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: egressCASecretName(ma)}, again)).To(Succeed())
		Expect(again.Data[corev1.TLSCertKey]).To(Equal(caSecret.Data[corev1.TLSCertKey]))

		By("the sandbox runs no sidecar: the vendor's API through the gateway, trusting the CA")
		sb := &SandboxReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			LiteLLM: r.LiteLLM, LiteLLMBaseURL: r.LiteLLMBaseURL, SystemNamespace: testDefaultNamespace}
		_, err = sb.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		template := &unstructured.Unstructured{}
		template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.TemplateName(ma)}, template)).To(Succeed())
		podSpec, _, _ := unstructured.NestedMap(template.Object, "spec", "podTemplate", "spec")
		Expect(podSpec).NotTo(HaveKey("initContainers"), "no guardian sidecar")
		containers := podSpec["containers"].([]any)
		Expect(containers).To(HaveLen(1))
		harnessC := containers[0].(map[string]any)
		env := harnessC["env"].([]any)
		Expect(env).To(ContainElement(map[string]any{"name": "AGENTIDP_MODEL_BASE_URL", "value": "https://api.anthropic.com/v1"}))
		Expect(env).To(ContainElement(map[string]any{"name": "AGENTIDP_MODEL_NAME", "value": "claude-sonnet-5"}))
		Expect(env).To(ContainElement(map[string]any{"name": "HTTPS_PROXY", "value": GuardianEgressURL(ma)}))
		Expect(env).To(ContainElement(map[string]any{"name": sandbox.EgressCAEnvVar, "value": sandbox.EgressCAMountDir + "/ca.crt"}))
		for _, e := range env {
			Expect(e.(map[string]any)).NotTo(HaveKey("valueFrom"), "no secret reaches the harness")
		}
		Expect(podSpec["volumes"]).To(ContainElement(HaveKeyWithValue("configMap", map[string]any{"name": egressCACertConfigMapName(ma)})))
	})

	It("waits, False/VendorCredentialMissing, until the credential Secret exists", func() {
		ma := vendorAgent(false)
		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("VendorCredentialMissing"))

		model := &KagentModelReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme())}
		outcome, err = model.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("VendorCredentialMissing"))
	})

	It("reports the model Ready, VendorHosted, without a ModelConfig", func() {
		ma := vendorAgent(true)
		model := &KagentModelReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme())}
		outcome, err := model.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("VendorHosted"))
		mc := &unstructured.Unstructured{}
		mc.SetGroupVersionKind(kagent.V1alpha3.ModelConfigGVK())
		err = k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: kagent.ModelConfigName(ma)}, mc)
		Expect(err).To(HaveOccurred(), "no ModelConfig for a vendor-hosted model")
	})

	It("sends the vendor's traffic where the operator's endpoints ConfigMap says", func() {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: modelvendor.EndpointsConfigMap, Namespace: testDefaultNamespace},
			Data: map[string]string{"anthropic": "upstream: mock-vendor.e2e.svc.cluster.local:443\ncaPEM: test-ca\n"}}
		Expect(k8sClient.Create(ctx, cm)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cm) })
		ma := vendorAgent(true)
		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		cfgCM := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: guardianConfigMapName(ma)}, cfgCM)).To(Succeed())
		cfg, err := intuticshim.UnmarshalConfig([]byte(cfgCM.Data[intuticshim.ConfigFileName]))
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Vendor.Upstream).To(Equal("mock-vendor.e2e.svc.cluster.local:443"))
		Expect(cfg.Vendor.UpstreamCAPEM).To(Equal("test-ca"))
		Expect(cfg.Vendor.Hosts).To(Equal([]string{"api.anthropic.com"}), "the sandbox still calls the vendor's own host")
	})
})
