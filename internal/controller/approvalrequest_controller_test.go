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
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

func TestDecidePhase(t *testing.T) {
	now := time.Now()
	future := metav1.NewTime(now.Add(time.Hour))
	past := metav1.NewTime(now.Add(-time.Hour))

	decision := func(verdict string) platformv1alpha1.ApprovalDecision {
		return platformv1alpha1.ApprovalDecision{By: "u", Verdict: verdict, DecidedAt: metav1.Now()}
	}

	cases := []struct {
		name         string
		decisions    []platformv1alpha1.ApprovalDecision
		minApprovals int32
		expiresAt    metav1.Time
		wantPhase    string
		wantRequeue  bool
	}{
		{"no decisions, not expired -> Pending", nil, 1, future, platformv1alpha1.ApprovalPhasePending, true},
		{"no decisions, expired -> Expired", nil, 1, past, platformv1alpha1.ApprovalPhaseExpired, false},
		{"one approve meets minApprovals=1 -> Approved", []platformv1alpha1.ApprovalDecision{decision("Approve")}, 1, future, platformv1alpha1.ApprovalPhaseApproved, false},
		{"one approve short of minApprovals=2 -> Pending", []platformv1alpha1.ApprovalDecision{decision("Approve")}, 2, future, platformv1alpha1.ApprovalPhasePending, true},
		{"two approves meet minApprovals=2 -> Approved", []platformv1alpha1.ApprovalDecision{decision("Approve"), decision("Approve")}, 2, future, platformv1alpha1.ApprovalPhaseApproved, false},
		{"a single deny wins even with enough approves -> Denied", []platformv1alpha1.ApprovalDecision{decision("Approve"), decision("Deny")}, 1, future, platformv1alpha1.ApprovalPhaseDenied, false},
		{"deny takes priority over expiry too", []platformv1alpha1.ApprovalDecision{decision("Deny")}, 1, past, platformv1alpha1.ApprovalPhaseDenied, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ar := &platformv1alpha1.ApprovalRequest{
				Spec: platformv1alpha1.ApprovalRequestSpec{ExpiresAt: tc.expiresAt},
				Status: platformv1alpha1.ApprovalRequestStatus{
					Decisions: tc.decisions,
				},
			}
			phase, requeueAfter := decidePhase(ar, tc.minApprovals, now)
			if phase != tc.wantPhase {
				t.Errorf("phase = %q, want %q", phase, tc.wantPhase)
			}
			if tc.wantRequeue && requeueAfter <= 0 {
				t.Errorf("requeueAfter = %v, want > 0", requeueAfter)
			}
			if !tc.wantRequeue && requeueAfter != 0 {
				t.Errorf("requeueAfter = %v, want 0 (terminal phase)", requeueAfter)
			}
		})
	}
}

var _ = Describe("ApprovalRequestReconciler", func() {
	newPolicy := func(name string, minApprovals int32) *platformv1alpha1.ApprovalPolicy {
		p := &platformv1alpha1.ApprovalPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1alpha1.ApprovalPolicySpec{
				Match:        platformv1alpha1.ApprovalMatch{ToolPatterns: []string{"*"}},
				MinApprovals: &minApprovals,
			},
		}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		return p
	}

	newRequest := func(name, policyRef string, expiresAt time.Time) *platformv1alpha1.ApprovalRequest {
		ar := &platformv1alpha1.ApprovalRequest{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec: platformv1alpha1.ApprovalRequestSpec{
				PolicyRef: policyRef,
				AgentRef:  "some-agent",
				Subject:   platformv1alpha1.ApprovalSubject{Kind: "ToolCall", Tool: "some-tool"},
				ExpiresAt: metav1.NewTime(expiresAt),
			},
		}
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		return ar
	}

	It("sets phase to Pending on first reconcile and requeues before expiry", func() {
		suffix := randSuffix()
		policy := newPolicy("ap-policy-"+suffix, 1)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, policy) })
		ar := newRequest("ar-pending-"+suffix, policy.Name, time.Now().Add(time.Hour))
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ar) })

		r := &ApprovalRequestReconciler{Client: k8sClient}
		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: ar.Name}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))

		got := &platformv1alpha1.ApprovalRequest{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(platformv1alpha1.ApprovalPhasePending))
		Expect(conditionStatus(got.Status.Conditions, conditionApprovalDecided)).To(Equal(metav1.ConditionFalse))
	})

	It("flips phase to Approved only once decisions cross the resolved policy's minApprovals", func() {
		suffix := randSuffix()
		policy := newPolicy("ap-policy-"+suffix, 2)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, policy) })
		ar := newRequest("ar-threshold-"+suffix, policy.Name, time.Now().Add(time.Hour))
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ar) })

		r := &ApprovalRequestReconciler{Client: k8sClient}
		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: ar.Name}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, ar)).To(Succeed())
		ar.Status.Decisions = append(ar.Status.Decisions, platformv1alpha1.ApprovalDecision{
			By: "admin", Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		// One of two required approvals — still Pending.
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, ar)).To(Succeed())
		Expect(ar.Status.Phase).To(Equal(platformv1alpha1.ApprovalPhasePending))

		// A second, distinct approver's decision meets minApprovals=2.
		ar.Status.Decisions = append(ar.Status.Decisions, platformv1alpha1.ApprovalDecision{
			By: "second-approver", Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero(), "a terminal phase needs no further requeue")

		got := &platformv1alpha1.ApprovalRequest{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(platformv1alpha1.ApprovalPhaseApproved))
		Expect(conditionStatus(got.Status.Conditions, conditionApprovalDecided)).To(Equal(metav1.ConditionTrue))
	})

	It("expires a still-Pending request exactly at spec.expiresAt via RequeueAfter, fail-closed", func() {
		suffix := randSuffix()
		policy := newPolicy("ap-policy-"+suffix, 1)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, policy) })
		ar := newRequest("ar-expiry-"+suffix, policy.Name, time.Now().Add(3*time.Second))
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ar) })

		r := &ApprovalRequestReconciler{Client: k8sClient}
		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: ar.Name}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		// metav1.Time round-trips through the API server at whole-second precision, so the
		// value read back can be up to ~1s short of the 3s requested — loose bounds instead
		// of a tight "~" match, since what matters here is "it requeues near expiry, not via
		// a tight poll loop," not the exact sub-second value.
		Expect(res.RequeueAfter).To(BeNumerically(">", time.Second))
		Expect(res.RequeueAfter).To(BeNumerically("<=", 3*time.Second))

		Eventually(func(g Gomega) {
			got := &platformv1alpha1.ApprovalRequest{}
			g.Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			g.Expect(got.Status.Phase).To(Equal(platformv1alpha1.ApprovalPhasePending))
		}).Should(Succeed())

		time.Sleep(3 * time.Second)
		res, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())

		got := &platformv1alpha1.ApprovalRequest{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(platformv1alpha1.ApprovalPhaseExpired))
	})

	It("falls back to the safe default minApprovals when policyRef is dangling", func() {
		suffix := randSuffix()
		ar := newRequest("ar-dangling-"+suffix, "does-not-exist-"+suffix, time.Now().Add(time.Hour))
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ar) })

		r := &ApprovalRequestReconciler{Client: k8sClient}
		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: ar.Name}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, ar)).To(Succeed())
		ar.Status.Decisions = append(ar.Status.Decisions, platformv1alpha1.ApprovalDecision{
			By: "admin", Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &platformv1alpha1.ApprovalRequest{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(platformv1alpha1.ApprovalPhaseApproved),
			"one approval must satisfy the safe default (1) when the policy no longer resolves")
	})
})
