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
	"encoding/json"
	"strings"

	dto "github.com/prometheus/client_model/go"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/metering/otelconfig"
)

var _ = Describe("TelemetryReconciler", func() {
	var r *TelemetryReconciler

	BeforeEach(func() {
		r = &TelemetryReconciler{Client: k8sClient}
	})

	It("resolves to the built-in fallback with no policyRef and no namespace default", func() {
		ma := newTestManagedAgent("telemetry-no-policy-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonNoPolicy))
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
	})

	It("resolves an explicit policyRef", func() {
		tp := &platformv1beta1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "telemetry-explicit-policy-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.TelemetryPolicySpec{SamplingPercent: int32Ptr(25), RetentionDays: int32Ptr(14)},
		}
		Expect(k8sClient.Create(ctx, tp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tp) })

		ma := newTestManagedAgent("telemetry-explicit-agent-" + randSuffix())
		ma.Spec.Telemetry.PolicyRef = tp.Name
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonPolicyApplied))

		settings, _, _, err := r.resolve(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(settings).To(Equal(TelemetrySettings{SamplingPercent: 25, RetentionDays: 14, ExportTarget: "UsageIngest",
			AnalyticsEnabled: true, AnalyticsSensitivity: "medium", AnalyticsModel: "ewma"}))
	})

	It("falls back to the namespace default TelemetryPolicy when policyRef is unset", func() {
		tp := &platformv1beta1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "telemetry-ns-default-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.TelemetryPolicySpec{Default: true, SamplingPercent: int32Ptr(50)},
		}
		Expect(k8sClient.Create(ctx, tp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tp) })

		ma := newTestManagedAgent("telemetry-default-agent-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonDefaultPolicyApplied))
	})

	It("reports False/PolicyNotFound for a dangling policyRef but resolves the built-in fallback, not a zero value", func() {
		ma := newTestManagedAgent("telemetry-dangling-" + randSuffix())
		ma.Spec.Telemetry.PolicyRef = "does-not-exist"
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonPolicyNotFound))
		Expect(outcome.Status).To(Equal(metav1.ConditionFalse))

		// Found live (Aug 2026): a naive implementation resolved TelemetrySettings{} (all
		// zeros) here — samplingPercent=0 tells usage-ingest to drop every event for this
		// agent, and retentionDays=0 to expire rows immediately. A misconfigured ref must
		// never silently produce worse behavior than no policy at all.
		settings, _, _, err := r.resolve(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(settings).To(Equal(builtInTelemetrySettings))
	})

	It("owns nothing per agent: Teardown is a no-op", func() {
		Expect(r.Teardown(ctx, &platformv1beta1.ManagedAgent{})).To(Succeed())
	})
})

var _ = Describe("TelemetryRenderReconciler", func() {
	var r *TelemetryRenderReconciler
	cmKey := types.NamespacedName{Name: telemetryConfigMapName, Namespace: testDefaultNamespace}

	BeforeEach(func() {
		r = &TelemetryRenderReconciler{
			Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			// Scoped to the test namespace rather than defaultSystemNamespace
			// ("agentidp-system") so this suite doesn't need that namespace to exist.
			ConfigMapNamespace: testDefaultNamespace,
		}
	})

	render := func() ctrl.Result {
		result, err := r.Reconcile(ctx, r.request())
		Expect(err).NotTo(HaveOccurred())
		return result
	}

	renderedConfigMap := func() corev1.ConfigMap {
		var cm corev1.ConfigMap
		Expect(k8sClient.Get(ctx, cmKey, &cm)).To(Succeed())
		return cm
	}

	renderedSettings := func(agentNamespace, agentName string) TelemetrySettings {
		cm := renderedConfigMap()
		raw, ok := cm.Data[litellm.KeyAlias(agentNamespace, agentName)]
		Expect(ok).To(BeTrue(), "no ConfigMap entry for %s/%s, data=%v", agentNamespace, agentName, cm.Data)
		var settings TelemetrySettings
		Expect(json.Unmarshal([]byte(raw), &settings)).To(Succeed())
		return settings
	}

	It("renders every agent's resolved settings — explicit policy, built-in fallback, and the fallback for a dangling ref", func() {
		tp := &platformv1beta1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "render-explicit-policy-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.TelemetryPolicySpec{SamplingPercent: int32Ptr(25), RetentionDays: int32Ptr(14)},
		}
		Expect(k8sClient.Create(ctx, tp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tp) })

		explicit := newTestManagedAgent("render-explicit-" + randSuffix())
		explicit.Spec.Telemetry.PolicyRef = tp.Name
		Expect(k8sClient.Update(ctx, explicit)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, explicit) })
		plain := newTestManagedAgent("render-plain-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, plain) })
		dangling := newTestManagedAgent("render-dangling-" + randSuffix())
		dangling.Spec.Telemetry.PolicyRef = "does-not-exist"
		Expect(k8sClient.Update(ctx, dangling)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, dangling) })

		render()
		Expect(renderedSettings(explicit.Namespace, explicit.Name)).To(Equal(TelemetrySettings{SamplingPercent: 25, RetentionDays: 14,
			ExportTarget: "UsageIngest", AnalyticsEnabled: true, AnalyticsSensitivity: "medium", AnalyticsModel: "ewma"}))
		Expect(renderedSettings(plain.Namespace, plain.Name)).To(Equal(builtInTelemetrySettings))
		// Found live (Aug 2026): a zero-valued entry here would tell usage-ingest to drop every
		// event and expire every row for the agent — a typo'd ref must fail open.
		Expect(renderedSettings(dangling.Namespace, dangling.Name)).To(Equal(builtInTelemetrySettings))
		Expect(renderedConfigMap().Annotations).To(HaveKey(telemetryRenderHashAnnotation))
	})

	It("renders once per burst: a trigger that recomputes the same hash writes nothing", func() {
		ma := newTestManagedAgent("render-burst-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		result := render()
		Expect(result.RequeueAfter).To(Equal(telemetryRenderResync))
		first := renderedConfigMap()
		renders := telemetryRenderCount()

		// The heartbeat of every agent, an AgentCard refresh, a resync: each maps to this same
		// request, and none changes the rendering.
		for range 3 {
			result = render()
			Expect(result.RequeueAfter).To(Equal(telemetryRenderResync))
		}
		Expect(renderedConfigMap().ResourceVersion).To(Equal(first.ResourceVersion))
		Expect(telemetryRenderCount()).To(Equal(renders), "agentidp_telemetry_renders_total must not move")

		By("a policy change renders again")
		tp := &platformv1beta1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "render-burst-default-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.TelemetryPolicySpec{Default: true, RetentionDays: int32Ptr(3)},
		}
		Expect(k8sClient.Create(ctx, tp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tp) })
		render()
		Expect(renderedSettings(ma.Namespace, ma.Name).RetentionDays).To(Equal(int32(3)))
		Expect(telemetryRenderCount()).To(Equal(renders + 1))

		By("a hand-deleted ConfigMap is rendered again although nothing else changed")
		cm := renderedConfigMap()
		Expect(k8sClient.Delete(ctx, &cm)).To(Succeed())
		render()
		Expect(renderedSettings(ma.Namespace, ma.Name).RetentionDays).To(Equal(int32(3)))
	})

	It("drops an agent from the rendering as soon as its deletionTimestamp is set", func() {
		ma := newTestManagedAgent("render-departing-" + randSuffix())
		Expect(controllerutil.AddFinalizer(ma, "test.agentidp.io/hold")).To(BeTrue())
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), ma)
			controllerutil.RemoveFinalizer(ma, "test.agentidp.io/hold")
			_ = k8sClient.Update(ctx, ma)
			_ = k8sClient.Delete(ctx, ma)
		})
		render()
		Expect(renderedConfigMap().Data).To(HaveKey(litellm.KeyAlias(ma.Namespace, ma.Name)))

		Expect(k8sClient.Delete(ctx, ma)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), ma)).To(Succeed())
		Expect(ma.DeletionTimestamp).NotTo(BeNil(), "the finalizer must hold the object")
		render()
		Expect(renderedConfigMap().Data).NotTo(HaveKey(litellm.KeyAlias(ma.Namespace, ma.Name)))
	})

	It("maps every watched event to the one request and admits only create, delete and spec changes", func() {
		other := &platformv1beta1.TelemetryPolicy{ObjectMeta: metav1.ObjectMeta{Name: "any", Namespace: "elsewhere"}}
		Expect(r.mapToRequest(ctx, other)).To(ConsistOf(r.request()))
		Expect(r.request().NamespacedName).To(Equal(cmKey))

		gen1 := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Name: "a", Generation: 1}}
		gen1Status := gen1.DeepCopy()
		gen1Status.ResourceVersion = "2"
		gen2 := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Name: "a", Generation: 2}}
		Expect(telemetryRenderTrigger.Create(event.CreateEvent{Object: gen1})).To(BeTrue())
		Expect(telemetryRenderTrigger.Delete(event.DeleteEvent{Object: gen1})).To(BeTrue())
		Expect(telemetryRenderTrigger.Update(event.UpdateEvent{ObjectOld: gen1, ObjectNew: gen2})).To(BeTrue())
		Expect(telemetryRenderTrigger.Update(event.UpdateEvent{ObjectOld: gen1, ObjectNew: gen1Status})).To(BeFalse(),
			"a status heartbeat must not trigger a render")
	})

	It("renders the collector config with a sampled export route per OTLP-exporting agent and pins its hash on the collector Deployment", func() {
		r.Collector = &CollectorOptions{
			ConfigMapName: "otel-collector-rendered-config-" + randSuffix(), DeploymentName: "otel-collector-" + randSuffix(),
			UsageIngestEndpoint: "http://usage-ingest:4318", QueueDir: "/var/lib/otelcol/queue",
		}
		replicas := int32(0)
		deploy := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: r.Collector.DeploymentName, Namespace: testDefaultNamespace},
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas,
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "otel-collector"}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "otel-collector"}},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "otel-collector", Image: "otel/opentelemetry-collector-contrib"}}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, deploy)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, deploy) })

		tp := &platformv1beta1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "telemetry-otlp-policy-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec: platformv1beta1.TelemetryPolicySpec{
				SamplingPercent: int32Ptr(25),
				Export:          platformv1beta1.TelemetryExportSpec{Target: "OTLP", Endpoint: "http://tenant-sink.team-a.svc.cluster.local:4318"},
			},
		}
		Expect(k8sClient.Create(ctx, tp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tp) })

		ma := newTestManagedAgent("telemetry-otlp-agent-" + randSuffix())
		ma.Spec.Telemetry.PolicyRef = tp.Name
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		render()

		var cm corev1.ConfigMap
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: r.Collector.ConfigMapName, Namespace: testDefaultNamespace}, &cm)).To(Succeed())
		rendered := cm.Data["config.yaml"]
		alias := litellm.KeyAlias(ma.Namespace, ma.Name)
		Expect(rendered).To(ContainSubstring(`span.attributes["metadata.user_api_key_alias"] == "`+alias+`"`), rendered)
		Expect(rendered).To(ContainSubstring("sampling_percentage: 25"), rendered)
		Expect(rendered).To(ContainSubstring("endpoint: http://tenant-sink.team-a.svc.cluster.local:4318"), rendered)
		Expect(rendered).To(ContainSubstring("endpoint: http://usage-ingest:4318"), "the billing pipeline is always present")
		Expect(strings.Count(rendered, "traces/ingest")).To(BeNumerically(">=", 2), "matched spans and default both reach billing")

		var got appsv1.Deployment
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: r.Collector.DeploymentName, Namespace: testDefaultNamespace}, &got)).To(Succeed())
		Expect(got.Spec.Template.Annotations).To(HaveKeyWithValue("agentidp.io/otel-config-hash", otelconfig.Hash([]byte(rendered))))
		Expect(got.Spec.Template.Spec.Containers).To(HaveLen(1), "the annotation-only apply must leave the Helm-owned pod spec intact")

		By("a hand-deleted collector ConfigMap is rendered again although the policies hash is unchanged")
		Expect(k8sClient.Delete(ctx, &cm)).To(Succeed())
		render()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: r.Collector.ConfigMapName, Namespace: testDefaultNamespace}, &cm)).To(Succeed())
		Expect(cm.Data["config.yaml"]).To(Equal(rendered))

		By("a policy back at the default target removes the route and changes the hash")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tp), tp)).To(Succeed())
		tp.Spec.Export = platformv1beta1.TelemetryExportSpec{Target: "UsageIngest"}
		Expect(k8sClient.Update(ctx, tp)).To(Succeed())
		render()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: r.Collector.ConfigMapName, Namespace: testDefaultNamespace}, &cm)).To(Succeed())
		Expect(cm.Data["config.yaml"]).NotTo(ContainSubstring("routing/agentidp"))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: r.Collector.DeploymentName, Namespace: testDefaultNamespace}, &got)).To(Succeed())
		Expect(got.Spec.Template.Annotations["agentidp.io/otel-config-hash"]).To(Equal(otelconfig.Hash([]byte(cm.Data["config.yaml"]))))
	})
})

func int32Ptr(v int32) *int32 { return &v }

// telemetryRenderCount reads agentidp_telemetry_renders_total.
func telemetryRenderCount() float64 {
	var m dto.Metric
	Expect(metricTelemetryRenders.Write(&m)).To(Succeed())
	return m.GetCounter().GetValue()
}

var _ = Describe("TelemetryRenderReconciler billing", func() {
	It("renders a billing agent's subject and credential key, projects the token, and reports BillingReady", func() {
		r := &TelemetryRenderReconciler{Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()), ConfigMapNamespace: testDefaultNamespace}
		suffix := randSuffix()

		billed := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "billing-tenant-" + suffix},
			Spec: platformv1beta1.TenantSpec{BillingAccountRef: "acct-" + suffix}}
		Expect(k8sClient.Create(ctx, billed)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, billed) })
		unbilled := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "free-tenant-" + suffix}}
		Expect(k8sClient.Create(ctx, unbilled)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, unbilled) })

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "openmeter-token-" + suffix, Namespace: testDefaultNamespace},
			StringData: map[string]string{"token": "om-secret-" + suffix}}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, secret) })

		tp := &platformv1beta1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "billing-policy-" + suffix, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.TelemetryPolicySpec{Billing: &platformv1beta1.TelemetryBillingSpec{
				Exporter: "openmeter", Endpoint: "http://openmeter.example:8888", CredentialSecretRef: secret.Name, Meters: []string{"usd_cost"}}},
		}
		Expect(k8sClient.Create(ctx, tp)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tp) })

		paying := newTestManagedAgent("billing-paying-" + suffix)
		paying.Spec.Telemetry.PolicyRef = tp.Name
		paying.Spec.TenantRef = billed.Name
		Expect(k8sClient.Update(ctx, paying)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, paying) })
		free := newTestManagedAgent("billing-free-" + suffix)
		free.Spec.Telemetry.PolicyRef = tp.Name
		free.Spec.TenantRef = unbilled.Name
		Expect(k8sClient.Update(ctx, free)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, free) })

		_, err := r.Reconcile(ctx, r.request())
		Expect(err).NotTo(HaveOccurred())

		var cm corev1.ConfigMap
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: telemetryConfigMapName, Namespace: testDefaultNamespace}, &cm)).To(Succeed())
		var payingSettings, freeSettings TelemetrySettings
		Expect(json.Unmarshal([]byte(cm.Data[litellm.KeyAlias(paying.Namespace, paying.Name)]), &payingSettings)).To(Succeed())
		Expect(json.Unmarshal([]byte(cm.Data[litellm.KeyAlias(free.Namespace, free.Name)]), &freeSettings)).To(Succeed())
		Expect(payingSettings.Billing).NotTo(BeNil())
		Expect(*payingSettings.Billing).To(Equal(metering.BillingSettings{Exporter: "openmeter", Endpoint: "http://openmeter.example:8888",
			Subject: "acct-" + suffix, CredentialKey: testDefaultNamespace + "--" + tp.Name, Meters: []string{"usd_cost"}}))
		Expect(freeSettings.Billing).To(BeNil(), "no billingAccountRef, no export")

		var creds corev1.Secret
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: billingCredentialsSecretName, Namespace: testDefaultNamespace}, &creds)).To(Succeed())
		Expect(string(creds.Data[testDefaultNamespace+"--"+tp.Name])).To(Equal("om-secret-" + suffix))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tp), tp)).To(Succeed())
		cond := apimeta.FindStatusCondition(tp.Status.Conditions, platformv1beta1.ConditionBillingReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(reasonBillingNoBillingAccountRef))
		Expect(cond.Message).To(ContainSubstring(free.Name))

		By("a subject for every agent turns the condition True; a second identical render writes nothing")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(unbilled), unbilled)).To(Succeed())
		unbilled.Spec.BillingAccountRef = "acct-free-" + suffix
		Expect(k8sClient.Update(ctx, unbilled)).To(Succeed())
		_, err = r.Reconcile(ctx, r.request())
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tp), tp)).To(Succeed())
		cond = apimeta.FindStatusCondition(tp.Status.Conditions, platformv1beta1.ConditionBillingReady)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(reasonBillingSubjectsResolved))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: telemetryConfigMapName, Namespace: testDefaultNamespace}, &cm)).To(Succeed())
		rv := cm.ResourceVersion
		_, err = r.Reconcile(ctx, r.request())
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: telemetryConfigMapName, Namespace: testDefaultNamespace}, &cm)).To(Succeed())
		Expect(cm.ResourceVersion).To(Equal(rv))

		By("a missing credential Secret is reported, and nothing is projected for it")
		Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
		Eventually(func() error { return k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}) }).ShouldNot(Succeed())
		_, err = r.Reconcile(ctx, r.request())
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tp), tp)).To(Succeed())
		cond = apimeta.FindStatusCondition(tp.Status.Conditions, platformv1beta1.ConditionBillingReady)
		Expect(cond.Reason).To(Equal(reasonBillingCredentialNotFound))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: billingCredentialsSecretName, Namespace: testDefaultNamespace}, &creds)).To(Succeed())
		Expect(creds.Data).NotTo(HaveKey(testDefaultNamespace + "--" + tp.Name))
	})
})
