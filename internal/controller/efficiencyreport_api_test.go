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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// Member clusters write EfficiencyReports on the hub, so the schema is what bounds them.
var _ = Describe("EfficiencyReport API", func() {
	var report *platformv1beta1.EfficiencyReport

	filled := func() platformv1beta1.EfficiencyReportStatus {
		now := metav1.NewTime(time.Now().Truncate(time.Second))
		return platformv1beta1.EfficiencyReportStatus{
			CostSource:     platformv1beta1.CostSourceOpenCost,
			MonthlyCost:    ptr.To(resource.MustParse("730")),
			MonthlySavings: ptr.To(resource.MustParse("730m")),
			Findings: []platformv1beta1.EfficiencyFinding{{
				Type:           platformv1beta1.FindingIdlePool,
				Summary:        "No requests in 26h",
				Confidence:     platformv1beta1.ConfidenceHigh,
				Window:         metav1.Duration{Duration: 24 * time.Hour},
				Evidence:       []platformv1beta1.EfficiencyEvidence{{Name: "requests", Value: "0"}},
				MonthlySavings: ptr.To(resource.MustParse("730m")),
				Patch:          `{"spec":{"scaleToZero":true}}`,
				FirstObserved:  now,
			}},
			Candidates: []platformv1beta1.EfficiencyCandidate{{Type: platformv1beta1.FindingIdlePool, Key: "nvidia-l4", Since: now}},
			Conditions: []metav1.Condition{{
				Type: platformv1beta1.ConditionEvaluated, Status: metav1.ConditionTrue, Reason: "Evaluated", LastTransitionTime: now,
			}},
		}
	}

	BeforeEach(func() {
		report = &platformv1beta1.EfficiencyReport{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "effr-", Namespace: "default"},
			Spec: platformv1beta1.EfficiencyReportSpec{
				TargetRef: platformv1beta1.EfficiencyTargetRef{Kind: "ModelPool", Namespace: "default", Name: "pool"},
			},
		}
		Expect(k8sClient.Create(ctx, report)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, report)).To(Succeed()) })
	})

	It("keeps a full status", func() {
		report.Status = filled()
		Expect(k8sClient.Status().Update(ctx, report)).To(Succeed())

		got := &platformv1beta1.EfficiencyReport{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(report), got)).To(Succeed())
		Expect(got.Status.Findings).To(HaveLen(1))
		Expect(got.Status.Findings[0].Window.Duration).To(Equal(24 * time.Hour))
		Expect(got.Status.MonthlySavings.String()).To(Equal("730m"))
	})

	It("accepts no findings with the reason it was not evaluated", func() {
		report.Status = platformv1beta1.EfficiencyReportStatus{
			CostSource: platformv1beta1.CostSourceNone,
			Conditions: []metav1.Condition{{
				Type: platformv1beta1.ConditionEvaluated, Status: metav1.ConditionFalse,
				Reason: platformv1beta1.ReasonNoTrafficSignal, LastTransitionTime: metav1.Now(),
			}},
		}
		Expect(k8sClient.Status().Update(ctx, report)).To(Succeed())
	})

	It("accepts a cluster-scoped target", func() {
		node := &platformv1beta1.EfficiencyReport{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "effr-", Namespace: "default"},
			Spec: platformv1beta1.EfficiencyReportSpec{
				TargetRef: platformv1beta1.EfficiencyTargetRef{Kind: "RuntimeClass", Name: "gvisor"},
			},
		}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		Expect(k8sClient.Delete(ctx, node)).To(Succeed())
	})

	It("rejects a change of target", func() {
		report.Spec.TargetRef.Name = "another"
		err := k8sClient.Update(ctx, report)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got: %v", err)
		Expect(err).To(MatchError(ContainSubstring("targetRef is immutable")))
	})

	DescribeTable("rejects a status out of bounds",
		func(field string, breakIt func(*platformv1beta1.EfficiencyReportStatus)) {
			report.Status = filled()
			breakIt(&report.Status)
			err := k8sClient.Status().Update(ctx, report)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got: %v", err)
			Expect(err).To(MatchError(ContainSubstring(field)))
		},
		Entry("a ninth finding", "status.findings", func(s *platformv1beta1.EfficiencyReportStatus) {
			for len(s.Findings) < 9 {
				s.Findings = append(s.Findings, s.Findings[0])
			}
		}),
		Entry("a thirteenth evidence entry", "evidence", func(s *platformv1beta1.EfficiencyReportStatus) {
			for len(s.Findings[0].Evidence) < 13 {
				s.Findings[0].Evidence = append(s.Findings[0].Evidence, s.Findings[0].Evidence[0])
			}
		}),
		Entry("a seventeenth candidate", "status.candidates", func(s *platformv1beta1.EfficiencyReportStatus) {
			for len(s.Candidates) < 17 {
				s.Candidates = append(s.Candidates, s.Candidates[0])
			}
		}),
		Entry("a summary over 300 characters", "summary", func(s *platformv1beta1.EfficiencyReportStatus) {
			s.Findings[0].Summary = strings.Repeat("a", 301)
		}),
		Entry("a patch over 1024 characters", "patch", func(s *platformv1beta1.EfficiencyReportStatus) {
			s.Findings[0].Patch = strings.Repeat("a", 1025)
		}),
		Entry("an unknown finding type", "findings[0].type", func(s *platformv1beta1.EfficiencyReportStatus) {
			s.Findings[0].Type = "Wasteful"
		}),
		Entry("an unknown confidence", "confidence", func(s *platformv1beta1.EfficiencyReportStatus) {
			s.Findings[0].Confidence = "Certain"
		}),
		Entry("an unknown cost source", "costSource", func(s *platformv1beta1.EfficiencyReportStatus) {
			s.CostSource = "Invoice"
		}),
	)

	// The hub lists every member's reports through one typed cache: a value the API stores but Go
	// cannot decode would fail that list for all of them.
	DescribeTable("rejects a value the operator could not decode",
		func(value string, path ...string) {
			report.Status = filled()
			raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(report)
			Expect(err).NotTo(HaveOccurred())
			obj := &unstructured.Unstructured{Object: raw}
			obj.SetGroupVersionKind(platformv1beta1.SchemeGroupVersion.WithKind("EfficiencyReport"))
			status := raw["status"].(map[string]any)
			target := status
			if len(path) == 2 {
				target = status[path[0]].([]any)[0].(map[string]any)
			}
			target[path[len(path)-1]] = value

			err = k8sClient.Status().Update(ctx, obj)
			if err == nil {
				Expect(k8sClient.List(ctx, &platformv1beta1.EfficiencyReportList{})).To(Succeed(), "stored, and it breaks the typed list")
			}
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got: %v", err)
		},
		Entry("a window in words", "soon", "findings", "window"),
		Entry("a window that overflows", "99999999999h", "findings", "window"),
		Entry("a fractional exponent in the cost", "1e1.5", "monthlyCost"),
		Entry("a fractional exponent in the savings", "1e1.5", "monthlySavings"),
		Entry("a fractional exponent in a finding's savings", "1e1.5", "findings", "monthlySavings"),
		Entry("a lower-case time in a finding", "2026-01-01t00:00:00z", "findings", "firstObserved"),
		Entry("a lower-case time in a candidate", "2026-01-01t00:00:00z", "candidates", "since"),
		Entry("a lower-case time in a condition", "2026-01-01t00:00:00z", "conditions", "lastTransitionTime"),
	)
})
