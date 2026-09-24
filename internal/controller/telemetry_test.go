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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering/otelconfig"
)

var _ = Describe("TelemetryReconciler", func() {
	var r *TelemetryReconciler

	BeforeEach(func() {
		r = &TelemetryReconciler{
			Client: k8sClient, Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			// Scoped to the test namespace rather than defaultSystemNamespace
			// ("agentidp-system") so this suite doesn't need that namespace to exist.
			ConfigMapNamespace: testDefaultNamespace,
		}
	})

	renderedSettings := func(agentNamespace, agentName string) TelemetrySettings {
		var cm corev1.ConfigMap
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: telemetryConfigMapName, Namespace: testDefaultNamespace}, &cm)).To(Succeed())
		raw, ok := cm.Data[litellm.KeyAlias(agentNamespace, agentName)]
		Expect(ok).To(BeTrue(), "no ConfigMap entry for %s/%s, data=%v", agentNamespace, agentName, cm.Data)
		var settings TelemetrySettings
		Expect(json.Unmarshal([]byte(raw), &settings)).To(Succeed())
		return settings
	}

	It("resolves to the built-in fallback with no policyRef and no namespace default", func() {
		ma := newTestManagedAgent("telemetry-no-policy-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonNoPolicy))

		Eventually(func() TelemetrySettings {
			return renderedSettings(ma.Namespace, ma.Name)
		}).Should(Equal(builtInTelemetrySettings))
	})

	It("resolves an explicit policyRef and renders its settings into the shared ConfigMap", func() {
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

		Eventually(func() TelemetrySettings {
			return renderedSettings(ma.Namespace, ma.Name)
		}).Should(Equal(TelemetrySettings{SamplingPercent: 25, RetentionDays: 14, ExportTarget: "UsageIngest",
			AnalyticsEnabled: true, AnalyticsSensitivity: "medium"}))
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

	It("reports False/PolicyNotFound for a dangling policyRef but still renders the built-in fallback, not a zero-valued entry", func() {
		ma := newTestManagedAgent("telemetry-dangling-" + randSuffix())
		ma.Spec.Telemetry.PolicyRef = "does-not-exist"
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonPolicyNotFound))

		// Found live (Aug 2026): a naive implementation rendered TelemetrySettings{} (all
		// zeros) here — samplingPercent=0 tells usage-ingest to drop every event for this
		// agent, and retentionDays=0 to expire rows immediately. A misconfigured ref must
		// never silently produce worse behavior than no policy at all.
		Eventually(func() TelemetrySettings {
			return renderedSettings(ma.Namespace, ma.Name)
		}).Should(Equal(builtInTelemetrySettings))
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

		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())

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

		By("a policy back at the default target removes the route and changes the hash")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tp), tp)).To(Succeed())
		tp.Spec.Export = platformv1beta1.TelemetryExportSpec{Target: "UsageIngest"}
		Expect(k8sClient.Update(ctx, tp)).To(Succeed())
		_, err = r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: r.Collector.ConfigMapName, Namespace: testDefaultNamespace}, &cm)).To(Succeed())
		Expect(cm.Data["config.yaml"]).NotTo(ContainSubstring("routing/agentidp"))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: r.Collector.DeploymentName, Namespace: testDefaultNamespace}, &got)).To(Succeed())
		Expect(got.Spec.Template.Annotations["agentidp.io/otel-config-hash"]).To(Equal(otelconfig.Hash([]byte(cm.Data["config.yaml"]))))
	})
})

func int32Ptr(v int32) *int32 { return &v }
