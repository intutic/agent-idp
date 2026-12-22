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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// Member clusters write PlacedAgentReports on the hub, so the schema is what bounds them.
var _ = Describe("PlacedAgentReport API", func() {
	full := func() *platformv1beta1.PlacedAgentReport {
		hour := time.Now().UTC().Truncate(time.Hour)
		r := &platformv1beta1.PlacedAgentReport{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "par-", Namespace: "default"},
			Spec: platformv1beta1.PlacedAgentReportSpec{
				AgentNamespace: "team", AgentName: "helper", Phase: "Ready",
				Conditions: []metav1.Condition{{
					Type: platformv1beta1.ConditionReady, Status: metav1.ConditionTrue, Reason: "Ready", LastTransitionTime: metav1.NewTime(hour),
				}},
				ReportTime: metav1.NewTime(hour),
			},
		}
		for i := range platformv1beta1.MaxReportedUsage {
			r.Spec.Usage = append(r.Spec.Usage, platformv1beta1.ReportedUsage{
				BucketStart: metav1.NewTime(hour.Add(-time.Duration(i/7) * time.Hour)), Meter: "tokens_in", Value: resource.MustParse("0.000125"),
			})
		}
		return r
	}

	It("keeps a full report", func() {
		report := full()
		Expect(k8sClient.Create(ctx, report)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, report)).To(Succeed()) })
		got := &platformv1beta1.PlacedAgentReport{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(report), got)).To(Succeed())
		Expect(got.Spec.Usage).To(HaveLen(platformv1beta1.MaxReportedUsage))
		Expect(got.Spec.Usage[0].Value.String()).To(Equal("125u"))
	})

	It("lets a member record as much usage on the agent as in the report", func() {
		ma := &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "par-", Namespace: "default"},
			Spec: platformv1beta1.ManagedAgentSpec{Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model: platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "m"}},
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, ma)).To(Succeed()) })
		ma.Status.ReportedUsage = full().Spec.Usage
		Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())
	})

	// The hub reads every member's reports through one typed cache: a value the API stores but Go
	// cannot decode would fail that cache's list for all of them.
	DescribeTable("rejects a value the hub could not decode",
		func(value string, path ...string) {
			raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(full())
			Expect(err).NotTo(HaveOccurred())
			obj := &unstructured.Unstructured{Object: raw}
			obj.SetGroupVersionKind(platformv1beta1.SchemeGroupVersion.WithKind("PlacedAgentReport"))
			target := raw["spec"].(map[string]any)
			if len(path) == 2 {
				target = target[path[0]].([]any)[0].(map[string]any)
			}
			target[path[len(path)-1]] = value

			err = k8sClient.Create(ctx, obj)
			if err == nil {
				DeferCleanup(func() { Expect(k8sClient.Delete(ctx, obj)).To(Succeed()) })
				Expect(k8sClient.List(ctx, &platformv1beta1.PlacedAgentReportList{})).To(Succeed(), "stored, and it breaks the typed list")
			}
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got: %v", err)
		},
		Entry("a fractional exponent in the usage", "1e1.5", "usage", "value"),
		Entry("a lower-case time in the usage", "2026-01-01t00:00:00z", "usage", "bucketStart"),
		Entry("a lower-case report time", "2026-01-01t00:00:00z", "reportTime"),
		Entry("a lower-case time in a condition", "2026-01-01t00:00:00z", "conditions", "lastTransitionTime"),
	)
})
