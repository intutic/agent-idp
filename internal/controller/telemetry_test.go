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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/litellm"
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
		tp := &platformv1alpha1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "telemetry-explicit-policy-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec:       platformv1alpha1.TelemetryPolicySpec{SamplingPercent: int32Ptr(25), RetentionDays: int32Ptr(14)},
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
		tp := &platformv1alpha1.TelemetryPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "telemetry-ns-default-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec:       platformv1alpha1.TelemetryPolicySpec{Default: true, SamplingPercent: int32Ptr(50)},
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
})

func int32Ptr(v int32) *int32 { return &v }
