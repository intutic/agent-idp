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

package v1alpha1

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// envtestAdminUsername is the identity every request through this suite's k8sClient
// authenticates as — envtest's own default admin user, provisioned by
// sigs.k8s.io/controller-runtime/pkg/envtest (Server.Start): `User{Name: "admin",
// Groups: []string{"system:masters"}}`. Every "decision accepted" spec below needs the
// EXACT real identity to construct a status.decisions[].by value the webhook will accept —
// there is no other client identity available in this test binary to approve as.
const envtestAdminUsername = "admin"

var _ = Describe("ApprovalRequest status-subresource webhook", func() {
	newRequest := func(name string) *platformv1alpha1.ApprovalRequest {
		return &platformv1alpha1.ApprovalRequest{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: platformv1alpha1.ApprovalRequestSpec{
				PolicyRef: "some-policy",
				AgentRef:  "some-agent",
				Subject:   platformv1alpha1.ApprovalSubject{Kind: "ToolCall", Tool: "some-tool"},
				ExpiresAt: metav1.NewTime(metav1.Now().Add(3600e9)),
			},
		}
	}

	It("accepts a decision whose by matches the real authenticated user, on a Pending request", func() {
		ar := newRequest(uniqueName("ar-accept"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ar) })

		ar.Status.Phase = platformv1alpha1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		ar.Status.Decisions = append(ar.Status.Decisions, platformv1alpha1.ApprovalDecision{
			By: envtestAdminUsername, Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())
	})

	It("denies an impersonated decision (by != the authenticated user)", func() {
		ar := newRequest(uniqueName("ar-impersonate"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ar) })

		ar.Status.Phase = platformv1alpha1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		ar.Status.Decisions = append(ar.Status.Decisions, platformv1alpha1.ApprovalDecision{
			By: "someone-else-entirely", Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		err := k8sClient.Status().Update(ctx, ar)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must match the authenticated user"))
	})

	It("denies a decision on an already-terminal request", func() {
		ar := newRequest(uniqueName("ar-terminal"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ar) })

		ar.Status.Phase = platformv1alpha1.ApprovalPhaseExpired
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		ar.Status.Decisions = append(ar.Status.Decisions, platformv1alpha1.ApprovalDecision{
			By: envtestAdminUsername, Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		err := k8sClient.Status().Update(ctx, ar)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("already Expired"))
	})

	It("denies mutating an existing decision entry", func() {
		ar := newRequest(uniqueName("ar-mutate"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ar) })

		ar.Status.Phase = platformv1alpha1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		ar.Status.Decisions = []platformv1alpha1.ApprovalDecision{
			{By: envtestAdminUsername, Verdict: "Approve", DecidedAt: metav1.Now()},
		}
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		ar.Status.Decisions[0].Verdict = "Deny"
		err := k8sClient.Status().Update(ctx, ar)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("immutable"))
	})

	It("denies a status update that changes phase and adds a decision in the same request", func() {
		ar := newRequest(uniqueName("ar-bundled"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ar) })

		ar.Status.Phase = platformv1alpha1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		ar.Status.Phase = platformv1alpha1.ApprovalPhaseApproved
		ar.Status.Decisions = append(ar.Status.Decisions, platformv1alpha1.ApprovalDecision{
			By: envtestAdminUsername, Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		err := k8sClient.Status().Update(ctx, ar)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("approvers append decisions only"))
	})

	It("allows a phase-only recompute that leaves decisions untouched", func() {
		ar := newRequest(uniqueName("ar-phase-only"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ar) })

		ar.Status.Phase = platformv1alpha1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		ar.Status.Phase = platformv1alpha1.ApprovalPhaseExpired
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())
	})

	It("denies mutating spec on the main resource (CEL self == oldSelf)", func() {
		ar := newRequest(uniqueName("ar-immutable-spec"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ar) })

		ar.Spec.AgentRef = "a-different-agent"
		err := k8sClient.Update(ctx, ar)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec is immutable"))
	})
})
