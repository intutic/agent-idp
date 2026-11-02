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
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gatewayextproc"
)

var _ = Describe("GatewayExtProcApprovalDecider", func() {
	It("records a service account's verdict when Kubernetes lets it decide there, and refuses everyone else", func() {
		ns := "verdict-" + randSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		ar := &platformv1beta1.ApprovalRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ar-1", Namespace: ns},
			Spec: platformv1beta1.ApprovalRequestSpec{PolicyRef: "gate", AgentRef: "planner",
				Subject: platformv1beta1.ApprovalSubject{Kind: "ModelCall"}, ExpiresAt: metav1.NewTime(time.Now().Add(time.Hour))},
		}
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		ar.Status.Phase = platformv1beta1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "approver", Namespace: ns}, Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{platformv1beta1.GroupVersion.Group}, Resources: []string{"approvalrequests/status"}, Verbs: []string{"update"}}}}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "approver", Namespace: ns},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "approver"},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "ops", Namespace: ns}}})).To(Succeed())

		const issuer = "https://kubernetes.default.svc"
		d := &GatewayExtProcApprovalDecider{Client: k8sClient, Issuer: func(context.Context) (string, error) { return issuer, nil }}
		sa := func(name string) gatewayextproc.Caller {
			return gatewayextproc.Caller{Issuer: issuer, Subject: "system:serviceaccount:" + ns + ":" + name}
		}
		approve := gatewayextproc.Verdict{Namespace: ns, Name: "ar-1", Verdict: "Approve", Comment: "go"}

		By("a person (another issuer), a service account without the right, another agent: refused")
		Expect(d.Decide(ctx, gatewayextproc.Caller{Issuer: "https://dex", Subject: "system:serviceaccount:" + ns + ":ops"}, ns, "planner", approve)).
			To(MatchError(ContainSubstring("service account of this cluster")))
		Expect(d.Decide(ctx, sa("intern"), ns, "planner", approve)).To(MatchError(ContainSubstring("may not decide approvals")))
		Expect(d.Decide(ctx, sa("ops"), ns, "other-agent", approve)).To(MatchError(ContainSubstring("is not one of agent")))

		By("the approver's verdict is its own decision")
		Expect(d.Decide(ctx, sa("ops"), ns, "planner", approve)).To(Succeed())
		got := &platformv1beta1.ApprovalRequest{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ar), got)).To(Succeed())
		Expect(got.Status.Decisions).To(HaveLen(1))
		Expect(got.Status.Decisions[0].By).To(Equal("system:serviceaccount:" + ns + ":ops"))
		Expect(got.Status.Decisions[0].Verdict).To(Equal("Approve"))
		Expect(d.Decide(ctx, sa("ops"), ns, "planner", approve)).To(MatchError(ContainSubstring("already decided")))
	})

	It("lets a trusted issuer's service account decide only as oidc:<subject>, bound by name, and nobody else", func() {
		ns := "verdict-ext-" + randSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		ar := &platformv1beta1.ApprovalRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ar-1", Namespace: ns},
			Spec: platformv1beta1.ApprovalRequestSpec{PolicyRef: "gate", AgentRef: "planner",
				Subject: platformv1beta1.ApprovalSubject{Kind: "ModelCall"}, ExpiresAt: metav1.NewTime(time.Now().Add(time.Hour))},
		}
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		ar.Status.Phase = platformv1beta1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "approver", Namespace: ns}, Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{platformv1beta1.GroupVersion.Group}, Resources: []string{"approvalrequests/status"}, Verbs: []string{"update"}}}})).To(Succeed())
		// "ops" is a LOCAL service account with the right; "oidc:...:remote" is bound by its external name.
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "approver", Namespace: ns},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "approver"},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.ServiceAccountKind, Name: "ops", Namespace: ns},
				{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "oidc:system:serviceaccount:other:remote"},
				// Everything in the "other" namespace's service-account group is allowed here: a LOCAL service account of
				// "other" would be, an external caller must not inherit it.
				{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:serviceaccounts:other"},
				{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:serviceaccounts"},
			}})).To(Succeed())

		const own, trusted = "https://kubernetes.default.svc", "https://other-cluster.example/issuer"
		issuerFn := func(context.Context) (string, error) { return own, nil }
		with := &GatewayExtProcApprovalDecider{Client: k8sClient, Issuer: issuerFn, TrustedIssuers: []string{trusted}}
		without := &GatewayExtProcApprovalDecider{Client: k8sClient, Issuer: issuerFn}
		approve := gatewayextproc.Verdict{Namespace: ns, Name: "ar-1", Verdict: "Approve", Comment: "go"}
		remote := gatewayextproc.Caller{Issuer: trusted, Subject: "system:serviceaccount:other:remote"}

		By("the same caller is refused when no issuer is trusted, and when its issuer is not the trusted one")
		Expect(without.Decide(ctx, remote, ns, "planner", approve)).To(MatchError(ContainSubstring("service account of this cluster")))
		Expect(with.Decide(ctx, gatewayextproc.Caller{Issuer: "https://elsewhere.example", Subject: remote.Subject}, ns, "planner", approve)).
			To(MatchError(ContainSubstring("service account of this cluster")))

		By("a trusted issuer's person (not a service account) is refused")
		Expect(with.Decide(ctx, gatewayextproc.Caller{Issuer: trusted, Subject: "alice@example.com"}, ns, "planner", approve)).
			To(MatchError(ContainSubstring("service account of this cluster")))

		By("a trusted issuer's service account named like the local one that has the right gains nothing from it")
		Expect(with.Decide(ctx, gatewayextproc.Caller{Issuer: trusted, Subject: "system:serviceaccount:" + ns + ":ops"}, ns, "planner", approve)).
			To(MatchError(ContainSubstring("may not decide approvals")))

		By("a trusted issuer's service account gets no service-account groups, so a group grant does not reach it")
		Expect(with.Decide(ctx, gatewayextproc.Caller{Issuer: trusted, Subject: "system:serviceaccount:other:stranger"}, ns, "planner", approve)).
			To(MatchError(ContainSubstring("may not decide approvals")))

		By("one RBAC-bound by its oidc: name decides, recorded under that name, once")
		Expect(with.Decide(ctx, remote, ns, "planner", approve)).To(Succeed())
		got := &platformv1beta1.ApprovalRequest{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ar), got)).To(Succeed())
		Expect(got.Status.Decisions).To(HaveLen(1))
		Expect(got.Status.Decisions[0].By).To(Equal("oidc:system:serviceaccount:other:remote"))
		Expect(with.Decide(ctx, remote, ns, "planner", approve)).To(MatchError(ContainSubstring("already decided")))
	})
})
