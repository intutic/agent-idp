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

package apiserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"time"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/platformpb"
	"github.com/intutic/agent-idp/pkg/platformpb/platformpbconnect"
)

var _ = Describe("API server over gRPC and Connect", func() {
	tokens := map[string]*User{}
	// newServer serves TLS with HTTP/2, which the gRPC protocol needs.
	newServer := func(store Store) *httptest.Server {
		httpClient, err := rest.HTTPClientFor(cfg)
		Expect(err).NotTo(HaveOccurred())
		mapper, err := apiutil.NewDynamicRESTMapper(cfg, httpClient)
		Expect(err).NotTo(HaveOccurred())
		s := &Server{
			Config: cfg, Scheme: scheme.Scheme, Mapper: mapper, Store: store,
			Authenticate: func(_ context.Context, token string) (*User, error) {
				if u, ok := tokens[token]; ok {
					return u, nil
				}
				return nil, errors.New("unknown token")
			},
		}
		srv := httptest.NewUnstartedServer(s.Handler())
		srv.EnableHTTP2 = true
		srv.StartTLS()
		return srv
	}
	// clients: the same service over the Connect protocol and over gRPC.
	clients := func(srv *httptest.Server) map[string]platformpbconnect.PlatformServiceClient {
		return map[string]platformpbconnect.PlatformServiceClient{
			"connect": platformpbconnect.NewPlatformServiceClient(srv.Client(), srv.URL),
			"grpc":    platformpbconnect.NewPlatformServiceClient(srv.Client(), srv.URL, connect.WithGRPC()),
		}
	}
	withToken := func(token string) func(http.Header) {
		return func(h http.Header) { h.Set("Authorization", "Bearer "+token) }
	}
	newNamespace := func() string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("grpc")}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		return ns.Name
	}
	newAgent := func(ns, name string) {
		Expect(k8sClient.Create(ctx, &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: platformv1beta1.ManagedAgentSpec{
				Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model:   platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "m"},
			},
		})).To(Succeed())
	}
	grant := func(ns, user string, resources, verbs []string) {
		role := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: uniqueName("role"), Namespace: ns},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{platformv1beta1.GroupVersion.Group}, Resources: resources, Verbs: verbs}},
		}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: role.Name, Namespace: ns},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: user}},
		})).To(Succeed())
	}
	pendingApproval := func(ns, name string) {
		ar := &platformv1beta1.ApprovalRequest{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: platformv1beta1.ApprovalRequestSpec{
				PolicyRef: "gate", AgentRef: "gated",
				Subject:   platformv1beta1.ApprovalSubject{Kind: "ToolCall", Tool: "deploy"},
				ExpiresAt: metav1.NewTime(time.Now().Add(time.Hour)),
			},
		}
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		ar.Status.Phase = platformv1beta1.ApprovalPhasePending
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())
	}

	It("answers a missing or unknown token with Unauthenticated on both protocols", func() {
		srv := newServer(nil)
		DeferCleanup(srv.Close)
		for proto, c := range clients(srv) {
			_, err := c.GetMe(ctx, connect.NewRequest(&platformpb.GetMeRequest{}))
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnauthenticated), proto)
			req := connect.NewRequest(&platformpb.GetMeRequest{})
			withToken("nope")(req.Header())
			_, err = c.GetMe(ctx, req)
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnauthenticated), proto)
		}
	})

	It("scopes agents by the caller's RBAC exactly as the JSON API does", func() {
		nsA, nsB := newNamespace(), newNamespace()
		newAgent(nsA, "alpha")
		newAgent(nsB, "beta")
		viewer := uniqueName("viewer")
		tokens["tok-"+viewer] = &User{Name: viewer}
		grant(nsA, viewer, []string{"managedagents", "agentcards", "agentsessions"}, []string{"get", "list"})
		alias := "ma-" + nsA + "-alpha"
		srv := newServer(&fakeStore{usage: map[string]metering.AgentUsage{alias: {TokensIn: 100, USDCost: 0.25}}})
		DeferCleanup(srv.Close)

		for proto, c := range clients(srv) {
			me := connect.NewRequest(&platformpb.GetMeRequest{})
			withToken("tok-" + viewer)(me.Header())
			user, err := c.GetMe(ctx, me)
			Expect(err).NotTo(HaveOccurred(), proto)
			Expect(user.Msg.GetUsername()).To(Equal(viewer))

			list := connect.NewRequest(&platformpb.ListAgentsRequest{})
			withToken("tok-" + viewer)(list.Header())
			agents, err := c.ListAgents(ctx, list)
			Expect(err).NotTo(HaveOccurred(), proto)
			Expect(agents.Msg.GetAgents()).To(HaveLen(1), proto)
			got := agents.Msg.GetAgents()[0]
			Expect(got.GetNamespace()).To(Equal(nsA))
			Expect(got.GetUsage_24H().GetUsdCost()).To(BeNumerically("==", 0.25))
			Expect(got.GetAnomalies_24H()).To(BeNumerically("==", 2))

			detail := connect.NewRequest(&platformpb.GetAgentRequest{Namespace: nsA, Name: "alpha"})
			withToken("tok-" + viewer)(detail.Header())
			d, err := c.GetAgent(ctx, detail)
			Expect(err).NotTo(HaveOccurred(), proto)
			Expect(d.Msg.GetAnomalies()).To(HaveLen(2))
			Expect(d.Msg.GetAnomalies()[1].GetAttribution()).To(HaveKeyWithValue("tokens_out_per_call", 0.6))

			other := connect.NewRequest(&platformpb.GetAgentRequest{Namespace: nsB, Name: "beta"})
			withToken("tok-" + viewer)(other.Header())
			_, err = c.GetAgent(ctx, other)
			Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied), proto)

			sessions := connect.NewRequest(&platformpb.ListSessionsRequest{})
			withToken("tok-" + viewer)(sessions.Header())
			_, err = c.ListSessions(ctx, sessions)
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), proto)
		}
	})

	It("records a decision only for an approver, and streams the inbox as it changes", func() {
		ns := newNamespace()
		pendingApproval(ns, "ar-1")
		reader, approver := uniqueName("reader"), uniqueName("approver")
		tokens["tok-"+reader] = &User{Name: reader}
		tokens["tok-"+approver] = &User{Name: approver}
		grant(ns, reader, []string{"approvalrequests"}, []string{"get", "list", "watch"})
		grant(ns, approver, []string{"approvalrequests"}, []string{"get", "list", "watch"})
		grant(ns, approver, []string{"approvalrequests/status"}, []string{"update", "patch"})
		srv := newServer(nil)
		DeferCleanup(srv.Close)
		c := clients(srv)["grpc"]

		By("the reader may not decide")
		deny := connect.NewRequest(&platformpb.DecideApprovalRequest{Namespace: ns, Name: "ar-1", Verdict: "Approve"})
		withToken("tok-" + reader)(deny.Header())
		_, err := c.DecideApproval(ctx, deny)
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))

		By("the approver's decision is attributed to them")
		approve := connect.NewRequest(&platformpb.DecideApprovalRequest{Namespace: ns, Name: "ar-1", Verdict: "Approve", Comment: "ok"})
		withToken("tok-" + approver)(approve.Header())
		out, err := c.DecideApproval(ctx, approve)
		Expect(err).NotTo(HaveOccurred())
		Expect(out.Msg.GetDecisions()).To(HaveLen(1))
		Expect(out.Msg.GetDecisions()[0].GetBy()).To(Equal(approver))
		again := connect.NewRequest(&platformpb.DecideApprovalRequest{Namespace: ns, Name: "ar-1", Verdict: "Deny"})
		withToken("tok-" + approver)(again.Header())
		_, err = c.DecideApproval(ctx, again)
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))

		By("a watch sends the current request, then one created after it started")
		watchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		DeferCleanup(cancel)
		watchReq := connect.NewRequest(&platformpb.WatchApprovalsRequest{Namespace: ns})
		withToken("tok-" + reader)(watchReq.Header())
		stream, err := c.WatchApprovals(watchCtx, watchReq)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = stream.Close() })
		Expect(stream.Receive()).To(BeTrue(), "%v", stream.Err())
		Expect(stream.Msg().GetType()).To(Equal(platformpb.ApprovalEvent_TYPE_ADDED))
		Expect(stream.Msg().GetApproval().GetName()).To(Equal("ar-1"))
		pendingApproval(ns, "ar-2")
		seen := false
		for !seen && stream.Receive() {
			seen = stream.Msg().GetApproval().GetName() == "ar-2"
		}
		Expect(seen).To(BeTrue(), "%v", stream.Err())

		By("a caller without watch is refused")
		nobody := uniqueName("nobody")
		tokens["tok-"+nobody] = &User{Name: nobody}
		refused := connect.NewRequest(&platformpb.WatchApprovalsRequest{Namespace: ns})
		withToken("tok-" + nobody)(refused.Header())
		s2, err := c.WatchApprovals(ctx, refused)
		Expect(err).NotTo(HaveOccurred())
		Expect(s2.Receive()).To(BeFalse())
		Expect(connect.CodeOf(s2.Err())).To(Equal(connect.CodePermissionDenied))

		got := &platformv1beta1.ApprovalRequest{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "ar-1"}, got)).To(Succeed())
		Expect(got.Status.Decisions[0].By).To(Equal(approver))
	})
})
