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
})
