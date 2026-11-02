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

package v1beta1

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// envtestAdminUsername is the identity every request through this suite's k8sClient
// authenticates as — envtest's own default admin user, provisioned by
// sigs.k8s.io/controller-runtime/pkg/envtest (Server.Start): `User{Name: "admin",
// Groups: []string{"system:masters"}}`. Every "decision accepted" spec below needs the
// EXACT real identity to construct a status.decisions[].by value the webhook will accept —
// there is no other client identity available in this test binary to approve as.
const envtestAdminUsername = "admin"

var _ = Describe("ApprovalRequest status-subresource webhook", func() {
	newRequest := func(name string) *platformv1beta1.ApprovalRequest {
		return &platformv1beta1.ApprovalRequest{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: platformv1beta1.ApprovalRequestSpec{
				PolicyRef: "some-policy",
				AgentRef:  "some-agent",
				Subject:   platformv1beta1.ApprovalSubject{Kind: "ToolCall", Tool: "some-tool"},
				ExpiresAt: metav1.NewTime(metav1.Now().Add(3600e9)),
			},
		}
	}

	It("accepts a decision whose by matches the real authenticated user, on a Pending request", func() {
		ar := newRequest(uniqueName("ar-accept"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { deleteAndWait(ar) })

		ar.Status.Phase = platformv1beta1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		ar.Status.Decisions = append(ar.Status.Decisions, platformv1beta1.ApprovalDecision{
			By: envtestAdminUsername, Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())
	})

	It("denies an impersonated decision (by != the authenticated user)", func() {
		ar := newRequest(uniqueName("ar-impersonate"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { deleteAndWait(ar) })

		ar.Status.Phase = platformv1beta1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		ar.Status.Decisions = append(ar.Status.Decisions, platformv1beta1.ApprovalDecision{
			By: "someone-else-entirely", Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		err := k8sClient.Status().Update(ctx, ar)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must match the authenticated user"))
	})

	It("accepts the delegate's decision for a service account that may decide there, and no other", func() {
		ar := newRequest(uniqueName("ar-delegated"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { deleteAndWait(ar) })
		ar.Status.Phase = platformv1beta1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("approver"), Namespace: testNamespace}, Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{platformv1beta1.GroupVersion.Group}, Resources: []string{"approvalrequests/status"}, Verbs: []string{"update"}}}}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role.Name, Namespace: testNamespace},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "ops", Namespace: testNamespace}}})).To(Succeed())

		// This suite's client is the delegate (the ext-proc, live).
		ar.Status.Decisions = append(ar.Status.Decisions, platformv1beta1.ApprovalDecision{
			By: "system:serviceaccount:" + testNamespace + ":intern", Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		err := k8sClient.Status().Update(ctx, ar)
		Expect(err).To(HaveOccurred(), "a service account that may not decide")
		Expect(err.Error()).To(ContainSubstring("must match the authenticated user"))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ar), ar)).To(Succeed())
		ar.Status.Decisions = append(ar.Status.Decisions, platformv1beta1.ApprovalDecision{
			By: "system:serviceaccount:" + testNamespace + ":ops", Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())
	})

	It("accepts the delegate's decision for a trusted issuer's service account only when RBAC binds its oidc: name", func() {
		ar := newRequest(uniqueName("ar-external"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { deleteAndWait(ar) })
		ar.Status.Phase = platformv1beta1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("ext-approver"), Namespace: testNamespace}, Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{platformv1beta1.GroupVersion.Group}, Resources: []string{"approvalrequests/status"}, Verbs: []string{"update"}}}}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		// A LOCAL service account "remote" has the right; the external one of the same name does not until it is bound by its oidc: name.
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role.Name, Namespace: testNamespace},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.ServiceAccountKind, Name: "remote", Namespace: "other"},
				{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:serviceaccounts:other"},
				{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:serviceaccounts"},
				{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "oidc:alice@example.com"},
			}})).To(Succeed())

		ar.Status.Decisions = append(ar.Status.Decisions, platformv1beta1.ApprovalDecision{
			By: "oidc:alice@example.com", Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		err := k8sClient.Status().Update(ctx, ar)
		Expect(err).To(HaveOccurred(), "an oidc: name that is not a service account, even one RBAC binds")
		Expect(err.Error()).To(ContainSubstring("must match the authenticated user"))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ar), ar)).To(Succeed())
		ar.Status.Decisions = []platformv1beta1.ApprovalDecision{{
			By: "oidc:system:serviceaccount:other:stranger", Verdict: "Approve", DecidedAt: metav1.Now(),
		}}
		err = k8sClient.Status().Update(ctx, ar)
		Expect(err).To(HaveOccurred(), "a group grant to the local service accounts does not reach an external one")
		Expect(err.Error()).To(ContainSubstring("must match the authenticated user"))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ar), ar)).To(Succeed())
		ar.Status.Decisions = append(ar.Status.Decisions, platformv1beta1.ApprovalDecision{
			By: "oidc:system:serviceaccount:other:remote", Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		err = k8sClient.Status().Update(ctx, ar)
		Expect(err).To(HaveOccurred(), "the external name is not the local service account of the same name")
		Expect(err.Error()).To(ContainSubstring("must match the authenticated user"))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ar), ar)).To(Succeed())
		binding := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: role.Name}, binding)).To(Succeed())
		binding.Subjects = append(binding.Subjects, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "oidc:system:serviceaccount:other:remote"})
		Expect(k8sClient.Update(ctx, binding)).To(Succeed())
		Eventually(func() error {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ar), ar)).To(Succeed())
			ar.Status.Decisions = []platformv1beta1.ApprovalDecision{{
				By: "oidc:system:serviceaccount:other:remote", Verdict: "Approve", DecidedAt: metav1.Now(),
			}}
			return k8sClient.Status().Update(ctx, ar)
		}, "10s", "500ms").Should(Succeed())
	})

	It("denies a decision on an already-terminal request", func() {
		ar := newRequest(uniqueName("ar-terminal"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { deleteAndWait(ar) })

		ar.Status.Phase = platformv1beta1.ApprovalPhaseExpired
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		ar.Status.Decisions = append(ar.Status.Decisions, platformv1beta1.ApprovalDecision{
			By: envtestAdminUsername, Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		err := k8sClient.Status().Update(ctx, ar)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("already Expired"))
	})

	It("denies mutating an existing decision entry", func() {
		ar := newRequest(uniqueName("ar-mutate"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { deleteAndWait(ar) })

		ar.Status.Phase = platformv1beta1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		ar.Status.Decisions = []platformv1beta1.ApprovalDecision{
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
		DeferCleanup(func() { deleteAndWait(ar) })

		ar.Status.Phase = platformv1beta1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		ar.Status.Phase = platformv1beta1.ApprovalPhaseApproved
		ar.Status.Decisions = append(ar.Status.Decisions, platformv1beta1.ApprovalDecision{
			By: envtestAdminUsername, Verdict: "Approve", DecidedAt: metav1.Now(),
		})
		err := k8sClient.Status().Update(ctx, ar)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("approvers append decisions only"))
	})

	It("allows a phase-only recompute that leaves decisions untouched", func() {
		ar := newRequest(uniqueName("ar-phase-only"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { deleteAndWait(ar) })

		ar.Status.Phase = platformv1beta1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		ar.Status.Phase = platformv1beta1.ApprovalPhaseExpired
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())
	})

	It("denies mutating spec on the main resource (CEL self == oldSelf)", func() {
		ar := newRequest(uniqueName("ar-immutable-spec"))
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		DeferCleanup(func() { deleteAndWait(ar) })

		ar.Spec.AgentRef = "a-different-agent"
		err := k8sClient.Update(ctx, ar)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec is immutable"))
	})
})
