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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/netpolicy"
	"github.com/intutic/agent-idp/pkg/sandbox"
	"k8s.io/utils/ptr"
)

const testWarmPoolName = "pool-standard"

func newSandboxTestAgent(name string) *platformv1beta1.ManagedAgent {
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

// simulateSandboxAdoption stands in for agent-sandbox's own controller (which doesn't run
// under envtest): creates a Sandbox object and marks the claim Ready + adopted, the same
// shape a real bind/cold-create would leave behind.
func simulateSandboxAdoption(claim *unstructured.Unstructured, serviceFQDN string) {
	sb := &unstructured.Unstructured{}
	sb.SetGroupVersionKind(sandbox.SandboxGVK)
	sb.SetName(claim.GetName() + "-abc123")
	sb.SetNamespace(claim.GetNamespace())
	Expect(unstructured.SetNestedMap(sb.Object, map[string]any{
		"podTemplate": map[string]any{"spec": map[string]any{
			"containers": []any{map[string]any{"name": "harness", "image": testHarnessEchoImage}},
		}},
	}, "spec")).To(Succeed())
	Expect(k8sClient.Create(ctx, sb)).To(Succeed())
	if serviceFQDN != "" {
		Expect(unstructured.SetNestedField(sb.Object, serviceFQDN, "status", "serviceFQDN")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, sb)).To(Succeed())
	}
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, sb) })

	Expect(unstructured.SetNestedField(claim.Object, sb.GetName(), "status", "sandbox", "name")).To(Succeed())
	setUnstructuredCondition(claim, "Ready")
}

var _ = Describe("SandboxReconciler", func() {
	applier := &Applier{Client: nil, Scheme: nil}

	BeforeEach(func() {
		applier.Client = k8sClient
		applier.Scheme = k8sClient.Scheme()
	})

	It("reports NotRequested when sandbox.enabled is false", func() {
		ma := newSandboxTestAgent("sandbox-disabled-" + randSuffix())
		r := &SandboxReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: applier}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("SandboxDisabled"))
	})

	It("claims against a named shared pool, bootstraps TTL once, and resolves the endpoint once ready", func() {
		ma := newSandboxTestAgent("sandbox-shared-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), WarmPool: testWarmPoolName, TTLSeconds: 60}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &SandboxReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: applier}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("SandboxClaimNotReady"))
		Expect(ma.Status.SandboxTTLDeadline).NotTo(BeNil(), "TTL should bootstrap on first reconcile even before the claim is ready")
		firstDeadline := ma.Status.SandboxTTLDeadline.DeepCopy()

		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(sandbox.SandboxClaimGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.ClaimName(ma)}, live)).To(Succeed())
		warmPoolRef, _, _ := unstructured.NestedString(live.Object, "spec", "warmPoolRef", "name")
		Expect(warmPoolRef).To(Equal(testWarmPoolName))

		By("reconciling again and confirming the TTL deadline does not reset forward")
		_, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		// The stored value round-trips through an RFC3339 (second-precision) string, so
		// compare within a second rather than requiring bit-for-bit equality — the point of
		// this assertion is that reconcileTTL did NOT re-bootstrap a fresh "now + ttl"
		// value, which would differ by ~ttlSeconds, not a fraction of a second.
		Expect(ma.Status.SandboxTTLDeadline.Time).To(BeTemporally("~", firstDeadline.Time, time.Second))

		By("simulating agent-sandbox adopting a Sandbox and marking the claim Ready")
		simulateSandboxAdoption(live, "sandbox-shared.default.svc.cluster.local")

		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("SandboxClaimReady"))
		Expect(ma.Status.Endpoint).To(Equal("http://sandbox-shared.default.svc.cluster.local:8080/v1/tasks"))

		By("tearing down deletes only the claim, never the shared pool")
		Expect(r.Teardown(ctx, ma)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(live), live)).NotTo(Succeed())
	})

	It("auto-creates a per-agent template and pool when warmPool is empty", func() {
		ma := newSandboxTestAgent("sandbox-auto-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Runtime: "gvisor"}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &SandboxReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: applier,
			SystemIngressPodSelectors: []map[string]string{{"gateway.networking.k8s.io/gateway-name": "agentidp-gateway"}}}

		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())

		template := &unstructured.Unstructured{}
		template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.TemplateName(ma)}, template)).To(Succeed())
		containers, _, _ := unstructured.NestedSlice(template.Object, "spec", "podTemplate", "spec", "containers")
		Expect(containers).To(HaveLen(1))
		Expect(containers[0].(map[string]any)["image"]).To(Equal(ma.Spec.Harness.Image))
		ingress, _, _ := unstructured.NestedSlice(template.Object, "spec", "networkPolicy", "ingress")
		Expect(ingress).To(HaveLen(2), "same-namespace probes plus the gateway callers")
		system := ingress[1].(map[string]any)["from"].([]any)[0].(map[string]any)
		Expect(system["podSelector"]).To(HaveKeyWithValue("matchLabels",
			HaveKeyWithValue("gateway.networking.k8s.io/gateway-name", "agentidp-gateway")),
			"ingress from the system namespace is narrowed to the gateway proxy pods")

		pool := &unstructured.Unstructured{}
		pool.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.WarmPoolName(ma)}, pool)).To(Succeed())
		replicas, _, _ := unstructured.NestedInt64(pool.Object, "spec", "replicas")
		Expect(replicas).To(BeEquivalentTo(0))

		claim := &unstructured.Unstructured{}
		claim.SetGroupVersionKind(sandbox.SandboxClaimGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.ClaimName(ma)}, claim)).To(Succeed())
		warmPoolRef, _, _ := unstructured.NestedString(claim.Object, "spec", "warmPoolRef", "name")
		Expect(warmPoolRef).To(Equal(sandbox.WarmPoolName(ma)))

		By("tearing down deletes the claim, pool, and template")
		Expect(r.Teardown(ctx, ma)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), claim)).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pool), pool)).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(template), template)).NotTo(Succeed())
	})

	It("injects the guardian sidecar and provisions its virtual key when LiteLLM is configured", func() {
		srv, keys := fakeLiteLLMKeyServer()
		defer srv.Close()

		gp := &platformv1beta1.GuardrailPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: testGuardrailPolicyName, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.GuardrailPolicySpec{
				DLP: platformv1beta1.GuardrailDLPSpec{Secrets: ptr.To(true), Action: "redact"},
			},
		}
		Expect(k8sClient.Create(ctx, gp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, gp) })

		ma := newSandboxTestAgent("sandbox-guardian-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		ma.Spec.Guardrails.PolicyRef = testGuardrailPolicyName
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &SandboxReconciler{KagentAPI: kagent.V1alpha3,
			Client: k8sClient, Applier: applier,
			LiteLLM: litellm.NewClient(srv.URL, "sk-test", nil), LiteLLMBaseURL: srv.URL + "/v1",
		}

		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())

		By("provisioning a virtual key and its Secret")
		secretName := litellm.KeyAlias(ma.Namespace, ma.Name)
		Expect(*keys).To(HaveKey(secretName))
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: secretName}, secret)).To(Succeed())

		By("rendering the guardian config ConfigMap")
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: guardianConfigMapName(ma)}, cm)).To(Succeed())
		Expect(cm.Data[intuticshim.ConfigFileName]).To(ContainSubstring("secrets: true"))

		By("injecting the guardian sidecar and routing the harness through it")
		template := &unstructured.Unstructured{}
		template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.TemplateName(ma)}, template)).To(Succeed())
		containers, _, _ := unstructured.NestedSlice(template.Object, "spec", "podTemplate", "spec", "containers")
		Expect(containers).To(HaveLen(2), "expected the harness container plus the injected guardian sidecar")

		harnessContainer, _ := containers[0].(map[string]any)
		harnessEnv, _ := harnessContainer["env"].([]any)
		var sawLocalhost bool
		for _, e := range harnessEnv {
			entry, _ := e.(map[string]any)
			if entry["name"] == "AGENTIDP_MODEL_BASE_URL" {
				sawLocalhost = entry["value"] == "http://localhost:4000/v1"
			}
		}
		Expect(sawLocalhost).To(BeTrue(), "the harness must talk to guardian, not LiteLLM directly")

		guardianContainer, _ := containers[1].(map[string]any)
		Expect(guardianContainer["name"]).To(Equal("guardian"))

		By("pointing guardian's own upstream at LiteLLM's bare origin, not the /v1-suffixed kagent convention")
		guardianEnv, _ := guardianContainer["env"].([]any)
		var upstreamBaseURL string
		for _, e := range guardianEnv {
			entry, _ := e.(map[string]any)
			if entry["name"] == "GUARDIAN_UPSTREAM_BASE_URL" {
				upstreamBaseURL, _ = entry["value"].(string)
			}
		}
		// Regression test: guardian.Proxy.forward preserves the incoming request path
		// verbatim, and the harness already sends "/v1/chat/completions" — so if
		// UpstreamBaseURL also carried the "/v1" suffix LiteLLMBaseURL uses for kagent's
		// join-based ModelConfig.baseUrl convention, every request would 404 against
		// LiteLLM with a doubled "/v1/v1/..." path (caught live against a kind cluster,
		// not by proxy_test.go, which always exercises NewProxy against a bare
		// httptest.Server origin with no path suffix).
		Expect(upstreamBaseURL).To(Equal(srv.URL), "must not carry the /v1 suffix LiteLLMBaseURL uses for kagent")
	})

	It("hibernation=Suspend: no claim lifecycle, a workspace volume, suspends the Sandbox past the idle deadline and resumes on the gateway's stamp", func() {
		ma := newSandboxTestAgent("sandbox-suspend-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), TTLSeconds: 60,
			Hibernation: platformv1beta1.SandboxHibernationSuspend,
			Workspace:   &platformv1beta1.SandboxWorkspace{Size: resource.MustParse("1Gi")}}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		clock := time.Now()
		r := &SandboxReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: applier,
			Now: func() time.Time { return clock }}

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("SandboxClaimNotReady"))
		Expect(ma.Status.SandboxTTLDeadline).To(BeNil(), "a suspending sandbox's deadline follows activity, not the claim's creation")

		template := &unstructured.Unstructured{}
		template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.TemplateName(ma)}, template)).To(Succeed())
		vcts, _, _ := unstructured.NestedSlice(template.Object, "spec", "volumeClaimTemplates")
		Expect(vcts).To(HaveLen(1), "the workspace renders as the template's volume claim")

		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(sandbox.SandboxClaimGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.ClaimName(ma)}, live)).To(Succeed())
		_, found, _ := unstructured.NestedMap(live.Object, "spec", "lifecycle")
		Expect(found).To(BeFalse(), "a shutdownTime would delete the Sandbox at the deadline")

		By("the adopted Sandbox is Ready: the deadline is ttl after its creation")
		simulateSandboxAdoption(live, "sandbox-suspend.default.svc.cluster.local")
		sandboxName, _ := sandbox.ClaimSandboxName(live)
		sb := &unstructured.Unstructured{}
		sb.SetGroupVersionKind(sandbox.SandboxGVK)
		sbKey := client.ObjectKey{Namespace: ma.Namespace, Name: sandboxName}
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("SandboxClaimReady"))
		Expect(k8sClient.Get(ctx, sbKey, sb)).To(Succeed())
		Expect(ma.Status.SandboxTTLDeadline.Time).To(BeTemporally("~", sb.GetCreationTimestamp().Add(60*time.Second), 2*time.Second))
		Expect(ma.Status.Endpoint).To(ContainSubstring("sandbox-suspend.default.svc.cluster.local"))

		By("past the deadline the Sandbox is set Suspended under the hibernation field manager")
		clock = sb.GetCreationTimestamp().Add(2 * time.Minute)
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal(reasonSandboxSuspended))
		Expect(ma.Status.SandboxTTLDeadline).To(BeNil())
		Expect(k8sClient.Get(ctx, sbKey, sb)).To(Succeed())
		Expect(sandbox.SandboxOperatingMode(sb)).To(Equal(sandbox.OperatingModeSuspended))

		By("once the claim controller reports Suspended, the facet keeps saying so")
		suspendedAt := clock.Add(5 * time.Second)
		Expect(unstructured.SetNestedSlice(sb.Object, []any{map[string]any{
			"type": "Suspended", "status": "True", "reason": "PodTerminated", "message": "suspended",
			"lastTransitionTime": suspendedAt.UTC().Format(time.RFC3339),
		}}, "status", "conditions")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, sb)).To(Succeed())
		clock = suspendedAt.Add(time.Minute)
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonSandboxSuspended))
		Expect(k8sClient.Get(ctx, sbKey, sb)).To(Succeed())
		Expect(sandbox.SandboxOperatingMode(sb)).To(Equal(sandbox.OperatingModeSuspended))

		By("the gateway's last-activity stamp, newer than the suspension, sets it Running again")
		wake := suspendedAt.Add(2 * time.Minute)
		ma.Annotations = map[string]string{platformv1beta1.AnnotationLastActivity: wake.UTC().Format(time.RFC3339)}
		clock = wake.Add(time.Second)
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonSandboxResuming))
		Expect(k8sClient.Get(ctx, sbKey, sb)).To(Succeed())
		Expect(sandbox.SandboxOperatingMode(sb)).To(Equal(sandbox.OperatingModeRunning))

		By("Ready again: the next deadline is ttl after the resume")
		Expect(unstructured.SetNestedSlice(sb.Object, []any{}, "status", "conditions")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, sb)).To(Succeed())
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("SandboxClaimReady"))
		Expect(ma.Status.SandboxTTLDeadline.Time).To(BeTemporally("~", wake.Add(60*time.Second), 2*time.Second))
	})

	It("recreates an agent-scoped claim when the per-agent template changes (a tool bound after the sandbox started)", func() {
		ma := newSandboxTestAgent("sandbox-rehash-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		r := &SandboxReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: applier}

		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		claimKey := client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.ClaimName(ma)}
		claim := &unstructured.Unstructured{}
		claim.SetGroupVersionKind(sandbox.SandboxClaimGVK)
		Expect(k8sClient.Get(ctx, claimKey, claim)).To(Succeed())
		first := claim.GetAnnotations()[platformv1beta1.AnnotationSandboxTemplateHash]
		Expect(first).NotTo(BeEmpty(), "the claim records the template it was created from")
		firstUID := claim.GetUID()

		By("an unchanged template leaves the claim alone")
		_, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, claimKey, claim)).To(Succeed())
		Expect(claim.GetUID()).To(Equal(firstUID))

		By("a tool appearing in the template deletes the claim, then recreates it under the new hash")
		ma.Spec.Tools = []platformv1beta1.ToolSpec{{Name: "search", Kind: "Service", URL: "http://search.default.svc:9090"}}
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("SandboxRecreating"))
		Eventually(func() error {
			probe := &unstructured.Unstructured{}
			probe.SetGroupVersionKind(sandbox.SandboxClaimGVK)
			return k8sClient.Get(ctx, claimKey, probe)
		}).ShouldNot(Succeed())
		_, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, claimKey, claim)).To(Succeed())
		Expect(claim.GetUID()).NotTo(Equal(firstUID))
		second := claim.GetAnnotations()[platformv1beta1.AnnotationSandboxTemplateHash]
		Expect(second).NotTo(Equal(first))

		By("the template carries the same hash, which is what session claims read")
		template := &unstructured.Unstructured{}
		template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.TemplateName(ma)}, template)).To(Succeed())
		Expect(template.GetAnnotations()).To(HaveKeyWithValue(platformv1beta1.AnnotationSandboxTemplateHash, second))

		By("a new command rolls the sandbox the same way")
		ma.Spec.Harness.Command = []string{"/harness-echo", "--debug"}
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("SandboxRecreating"))
	})

	It("session scope: owns the pool but no claim, sizes the pool from warmReplicas, and requires the router (M5b)", func() {
		ma := newSandboxTestAgent("sandbox-session-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Scope: platformv1beta1.SandboxScopeSession, WarmReplicas: 2}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &SandboxReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			GatewayName: "agentidp-gateway", GatewayNamespace: testDefaultNamespace}
		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("SessionScopeRequiresGateway"), "no router address wired in")

		r.SessionRouterAddr = "agentidp-gateway-extproc.agentidp-system.svc.cluster.local:8080"
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("SandboxClaimsPerSession"))
		Expect(ma.Status.SandboxTTLDeadline).To(BeNil(), "no agent-level deadline: sessions carry their own")

		pool := &unstructured.Unstructured{}
		pool.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: sandbox.WarmPoolName(ma)}, pool)).To(Succeed())
		replicas, _, _ := unstructured.NestedInt64(pool.Object, "spec", "replicas")
		Expect(replicas).To(Equal(int64(2)))
		claim := &unstructured.Unstructured{}
		claim.SetGroupVersionKind(sandbox.SandboxClaimGVK)
		err = k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: sandbox.ClaimName(ma)}, claim)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the agent-level claim must not exist for scope=session")

		By("teardown removes a session claim carrying the agent label before the pool and template")
		session := &platformv1beta1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: "teardown-sess-" + randSuffix(), Namespace: testDefaultNamespace}}
		sc, err := sandbox.BuildSessionClaim(session, ma, sandbox.WarmPoolName(ma))
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Create(ctx, sc)).To(Succeed())
		Expect(r.Teardown(ctx, ma)).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), sc))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(pool), pool))).To(BeTrue())
	})

	It("rejects a Custom harness without an image at admission (CEL)", func() {
		ma := newSandboxTestAgent("custom-no-image-" + randSuffix())
		ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom}
		err := k8sClient.Create(ctx, ma)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("image is required when harness.type is Custom"))
	})

	It("admits turnTimeoutSeconds for a contract harness, renders it into the harness env, and refuses it for a Declarative one (CEL)", func() {
		ma := newSandboxTestAgent("declarative-timeout-" + randSuffix())
		ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative, TurnTimeoutSeconds: ptr.To(int32(60))}
		ma.Spec.Sandbox.Enabled = ptr.To(false)
		err := k8sClient.Create(ctx, ma)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("turnTimeoutSeconds is for a harness that speaks the Agent Runtime Contract"))

		custom := newSandboxTestAgent("custom-timeout-" + randSuffix())
		custom.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: "ghcr.io/x/y:1", TurnTimeoutSeconds: ptr.To(int32(90000))}
		err = k8sClient.Create(ctx, custom)
		Expect(err).To(HaveOccurred(), "a day is the most a turn may run")
		custom.Spec.Harness.TurnTimeoutSeconds = ptr.To(int32(1800))
		Expect(k8sClient.Create(ctx, custom)).To(Succeed())
	})

	It("reports HarnessClassNotFound until the type's class exists, builds from its image, and rolls the claim when the class changes", func() {
		ma := newSandboxTestAgent("sandbox-class-" + randSuffix())
		ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: "LangGraph"}
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &SandboxReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: applier}
		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal(reasonHarnessClassNotFound))

		class := &platformv1beta1.HarnessClass{
			ObjectMeta: metav1.ObjectMeta{Name: "langgraph"},
			Spec:       platformv1beta1.HarnessClassSpec{Image: platformv1beta1.HarnessClassImage{Repository: "ghcr.io/intutic/harness-langgraph", Tag: "dev"}},
		}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
		_, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		template := &unstructured.Unstructured{}
		template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.TemplateName(ma)}, template)).To(Succeed())
		Expect(sandbox.HarnessImage(template)).To(Equal("ghcr.io/intutic/harness-langgraph:dev"))

		By("a new class image rolls the agent's sandbox onto it")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(class), class)).To(Succeed())
		class.Spec.Image.Tag = "v2"
		Expect(k8sClient.Update(ctx, class)).To(Succeed())
		outcome, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonSandboxRecreating))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.TemplateName(ma)}, template)).To(Succeed())
		Expect(sandbox.HarnessImage(template)).To(Equal("ghcr.io/intutic/harness-langgraph:v2"))
	})
})

var _ = Describe("NetworkReconciler", func() {
	r := NetworkReconciler{}

	It("reports the namespace's WorkerPool policy for a kagent agent, and says when it is missing", func() {
		ma := newSandboxTestAgent("network-kagent-" + randSuffix())
		rr := NetworkReconciler{Client: k8sClient, Kagent: KagentOptions{API: kagent.V1alpha3}}
		policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
			Namespace: ma.Namespace, Name: netpolicy.WorkerPoolPolicyName(rr.Kagent.workerPool())}}
		_ = k8sClient.Delete(ctx, policy)
		outcome, err := rr.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))
		Expect(outcome.Reason).To(Equal("WorkerPoolNetworkPolicyMissing"))

		policy.Spec.PodSelector = metav1.LabelSelector{}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, policy) })
		outcome, err = rr.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("WorkerPoolNetworkPolicy"))
	})

	It("reports Reconciled for a sandboxed agent (the policy is embedded in its SandboxTemplate)", func() {
		ma := newSandboxTestAgent("network-sandboxed-" + randSuffix())
		ma.Spec.Sandbox.Enabled = ptr.To(true)
		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal("EmbeddedInSandboxTemplate"))
	})
})

var _ = Describe("SandboxGCSweeper", func() {
	It("deletes an auto-created pool whose ManagedAgent switched to a named shared pool", func() {
		ma := newSandboxTestAgent("gc-switched-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		applier := NewApplier(k8sClient, k8sClient.Scheme())
		r := &SandboxReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: applier}
		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())

		template := &unstructured.Unstructured{}
		template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.TemplateName(ma)}, template)).To(Succeed())

		By("switching the agent to a named shared pool, making the auto-created one stale")
		ma.Spec.Sandbox.WarmPool = testWarmPoolName
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())

		sweeper := &SandboxGCSweeper{Client: k8sClient}
		sweeper.sweep(ctx)

		pool := &unstructured.Unstructured{}
		pool.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.WarmPoolName(ma)}, pool)
		}).ShouldNot(Succeed())
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(template), template)
		}).ShouldNot(Succeed())
	})

	It("leaves an auto-created pool alone while its agent still needs it", func() {
		ma := newSandboxTestAgent("gc-live-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		applier := NewApplier(k8sClient, k8sClient.Scheme())
		r := &SandboxReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: applier}
		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())

		sweeper := &SandboxGCSweeper{Client: k8sClient}
		sweeper.sweep(ctx)

		pool := &unstructured.Unstructured{}
		pool.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
		Consistently(func() error {
			return k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.WarmPoolName(ma)}, pool)
		}, 2*time.Second, 500*time.Millisecond).Should(Succeed())
	})
})

var _ = Describe("GatewayExtProcWaker", func() {
	It("stamps last-activity only for agents that suspend on idle, throttled, and answers true only while hibernated", func() {
		waker := &GatewayExtProcWaker{Client: k8sClient}

		plain := newSandboxTestAgent("waker-plain-" + randSuffix())
		plain.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		Expect(k8sClient.Create(ctx, plain)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, plain) })
		Expect(waker.Wake(ctx, plain.Namespace, plain.Name)).To(BeFalse())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(plain), plain)).To(Succeed())
		Expect(plain.Annotations).NotTo(HaveKey(platformv1beta1.AnnotationLastActivity), "a Delete-mode sandbox is not stamped")

		napper := newSandboxTestAgent("waker-napper-" + randSuffix())
		napper.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Hibernation: platformv1beta1.SandboxHibernationSuspend}
		Expect(k8sClient.Create(ctx, napper)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, napper) })
		Expect(waker.Wake(ctx, napper.Namespace, napper.Name)).To(BeFalse(), "awake: the request goes upstream")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(napper), napper)).To(Succeed())
		first := napper.Annotations[platformv1beta1.AnnotationLastActivity]
		Expect(first).NotTo(BeEmpty(), "but the request is activity for the idle deadline")
		Expect(waker.Wake(ctx, napper.Namespace, napper.Name)).To(BeFalse())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(napper), napper)).To(Succeed())
		Expect(napper.Annotations[platformv1beta1.AnnotationLastActivity]).To(Equal(first), "throttled while awake")

		By("hibernated: a stale stamp is refreshed and the request is held back")
		stale := time.Now().Add(-agentResumeStampInterval - time.Second).UTC().Format(time.RFC3339)
		napper.Annotations[platformv1beta1.AnnotationLastActivity] = stale
		Expect(k8sClient.Update(ctx, napper)).To(Succeed())
		napper.Status.Phase = platformv1beta1.PhaseHibernated
		Expect(k8sClient.Status().Update(ctx, napper)).To(Succeed())
		Expect(waker.Wake(ctx, napper.Namespace, napper.Name)).To(BeTrue())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(napper), napper)).To(Succeed())
		Expect(napper.Annotations[platformv1beta1.AnnotationLastActivity]).NotTo(Equal(stale))
	})
})

type recordingInserter struct{ events []metering.UsageEvent }

func (r *recordingInserter) Insert(_ context.Context, e metering.UsageEvent) error {
	r.events = append(r.events, e)
	return nil
}

var _ = Describe("SandboxMeter", func() {
	It("writes one sandbox_seconds row per running sandbox per minute, keyed to the minute bucket", func() {
		suffix := randSuffix()
		ma := newSandboxTestAgent("meter-agent-" + suffix)
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		ma.Spec.TenantRef = "acme"
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionSandboxReady, metav1.ConditionTrue, "SandboxClaimReady", "")
		Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())

		idle := newSandboxTestAgent("meter-idle-" + suffix)
		idle.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}
		Expect(k8sClient.Create(ctx, idle)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, idle) })

		session := &platformv1beta1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: "meter-session-" + suffix, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.AgentSessionSpec{AgentRef: ma.Name, ContextID: "ctx-" + suffix}}
		Expect(k8sClient.Create(ctx, session)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, session) })
		session.Status.SandboxClaimRef = session.Name + "-sandbox"
		setCondition(&session.Status.Conditions, session.Generation, platformv1beta1.ConditionSandboxReady, metav1.ConditionTrue, "Ready", "")
		Expect(k8sClient.Status().Update(ctx, session)).To(Succeed())
		ended := &platformv1beta1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: "meter-ended-" + suffix, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.AgentSessionSpec{AgentRef: ma.Name, ContextID: "old-" + suffix}}
		Expect(k8sClient.Create(ctx, ended)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ended) })
		now := metav1.Now()
		ended.Status.SandboxClaimRef = ended.Name + "-sandbox"
		ended.Status.EndedAt = &now
		setCondition(&ended.Status.Conditions, ended.Generation, platformv1beta1.ConditionSandboxReady, metav1.ConditionTrue, "Ready", "")
		Expect(k8sClient.Status().Update(ctx, ended)).To(Succeed())

		sink := &recordingInserter{}
		clock := time.Date(2026, 9, 25, 22, 10, 37, 0, time.UTC)
		m := &SandboxMeter{Client: k8sClient, Store: sink, Now: func() time.Time { return clock }}
		n, err := m.EmitOnce(ctx)
		Expect(err).NotTo(HaveOccurred())

		var mine []metering.UsageEvent
		for _, e := range sink.events {
			if e.Agent == litellm.KeyAlias(ma.Namespace, ma.Name) {
				mine = append(mine, e)
			}
		}
		Expect(n).To(BeNumerically(">=", 2))
		Expect(mine).To(HaveLen(2), "the running session and the agent's own sandbox; not the ended session, not the agent without a Ready sandbox")
		bucket := time.Date(2026, 9, 25, 22, 10, 0, 0, time.UTC)
		for _, e := range mine {
			Expect(e.Meter).To(Equal(metering.MeterSandboxSeconds))
			Expect(e.Source).To(Equal(metering.SourceOperator))
			Expect(e.Value).To(Equal(60.0))
			Expect(e.Tenant).To(Equal("acme"))
			Expect(e.Timestamp).To(Equal(bucket))
			Expect(e.IdempotencyKey).To(HaveSuffix(":sandbox_seconds:" + bucket.Format(time.RFC3339)))
		}
		sessions := 0
		for _, e := range mine {
			if e.Session == session.Name {
				sessions++
			}
		}
		Expect(sessions).To(Equal(1))
		for _, e := range sink.events {
			Expect(e.Agent).NotTo(Equal(litellm.KeyAlias(idle.Namespace, idle.Name)))
		}
	})
})
