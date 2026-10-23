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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing/fstest"
	"time"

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
)

// fakeStore answers fixed usage so the join can be asserted; agents it never saw sum to zero.
type fakeStore struct {
	usage  map[string]metering.AgentUsage
	member map[string][]metering.ClusterUsage
}

func (f *fakeStore) SumMemberReportedByAgentSince(_ context.Context, agent string, _ time.Time) ([]metering.ClusterUsage, error) {
	return f.member[agent], nil
}
func (f *fakeStore) SumMemberReportedByTenantSince(_ context.Context, tenant string, _ time.Time) ([]metering.ClusterUsage, error) {
	return f.member[tenant], nil
}

func (f *fakeStore) SumByAgent(_ context.Context, agent string) (metering.AgentUsage, error) {
	return f.usage[agent], nil
}
func (f *fakeStore) SumByAgentSince(_ context.Context, agent string, _ time.Time) (metering.AgentUsage, error) {
	return f.usage[agent], nil
}
func (f *fakeStore) SumByTenantSince(_ context.Context, tenant string, _ time.Time) (metering.AgentUsage, error) {
	return f.usage[tenant], nil
}
func (f *fakeStore) CountAnomaliesSince(_ context.Context, agent string, _ time.Time) (int, error) {
	if _, ok := f.usage[agent]; ok {
		return 2, nil
	}
	return 0, nil
}
func (f *fakeStore) ListAnomaliesSince(_ context.Context, agent string, _ time.Time, _ int) ([]metering.Anomaly, error) {
	if _, ok := f.usage[agent]; ok {
		return []metering.Anomaly{{Agent: agent, Metric: "calls", Value: 40, Baseline: 2, Std: 2, Z: 19, Model: "ewma"},
			{Agent: agent, Metric: "tokens_out_per_call", Value: 1000, Baseline: 200, Std: 40, Z: 0.81, Model: "iforest",
				Attribution: map[string]float64{"tokens_out_per_call": 0.6, "usd_per_call": 0.4}}}, nil
	}
	return nil, nil
}

var _ = Describe("API server", func() {
	// Tokens are resolved by a stub: "tok-<user>" is user <user>. Impersonation and RBAC are real.
	tokens := map[string]*User{}
	newServer := func(store Store) *httptest.Server {
		httpClient, err := rest.HTTPClientFor(cfg)
		Expect(err).NotTo(HaveOccurred())
		mapper, err := apiutil.NewDynamicRESTMapper(cfg, httpClient)
		Expect(err).NotTo(HaveOccurred())
		s := &Server{
			Config: cfg, Scheme: scheme.Scheme, Mapper: mapper, Store: store,
			Console: fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<html>console</html>")}},
			Authenticate: func(_ context.Context, token string) (*User, error) {
				if u, ok := tokens[token]; ok {
					return u, nil
				}
				return nil, errors.New("unknown token")
			},
		}
		return httptest.NewServer(s.Handler())
	}
	get := func(srv *httptest.Server, token, path string) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return resp.StatusCode, body
	}
	post := func(srv *httptest.Server, token, path, body string) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	newNamespace := func() string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("api")}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		return ns.Name
	}
	newAgent := func(ns, name string) *platformv1beta1.ManagedAgent {
		ma := &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: platformv1beta1.ManagedAgentSpec{
				Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model:   platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "m"},
			},
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		return ma
	}
	// grant gives user the named verbs on resources (platform group) in ns.
	grant := func(ns, user string, resources, verbs []string) {
		role := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: uniqueName("role"), Namespace: ns},
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{platformv1beta1.GroupVersion.Group}, Resources: resources, Verbs: verbs},
			},
		}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: role.Name, Namespace: ns},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: user}},
		})).To(Succeed())
	}

	It("requires a bearer token and rejects an unknown one", func() {
		srv := newServer(nil)
		DeferCleanup(srv.Close)
		status, body := get(srv, "", "/api/v1/agents")
		Expect(status).To(Equal(http.StatusUnauthorized))
		Expect(body["error"]).To(ContainSubstring("bearer token"))
		status, _ = get(srv, "nope", "/api/v1/agents")
		Expect(status).To(Equal(http.StatusUnauthorized))
	})

	It("shows a caller exactly the agents their RBAC lets them list, joined with usage, and 403s the rest", func() {
		nsA, nsB := newNamespace(), newNamespace()
		agentA := newAgent(nsA, "alpha")
		newAgent(nsB, "beta")
		viewer := uniqueName("viewer")
		tokens["tok-"+viewer] = &User{Name: viewer}
		grant(nsA, viewer, []string{"managedagents", "agentcards", "agentsessions"}, []string{"get", "list"})

		alias := "ma-" + nsA + "-alpha"
		srv := newServer(&fakeStore{usage: map[string]metering.AgentUsage{alias: {TokensIn: 100, TokensOut: 50, USDCost: 0.25}},
			member: map[string][]metering.ClusterUsage{alias: {{Cluster: "eu", Operator: "ThirdParty", AgentUsage: metering.AgentUsage{TokensIn: 9}}}}})
		DeferCleanup(srv.Close)

		By("/me is the authenticated identity")
		status, body := get(srv, "tok-"+viewer, "/api/v1/me")
		Expect(status).To(Equal(http.StatusOK))
		Expect(body["username"]).To(Equal(viewer))

		By("the namespace list is the SAR-derived set the caller may list agents in")
		status, body = get(srv, "tok-"+viewer, "/api/v1/namespaces")
		Expect(status).To(Equal(http.StatusOK))
		Expect(body["namespaces"]).To(ConsistOf(nsA))

		By("the agent list carries only namespace A's agent, with its usage and anomaly count")
		status, body = get(srv, "tok-"+viewer, "/api/v1/agents")
		Expect(status).To(Equal(http.StatusOK))
		agents := body["agents"].([]any)
		Expect(agents).To(HaveLen(1))
		first := agents[0].(map[string]any)
		Expect(first["name"]).To(Equal("alpha"))
		Expect(first["namespace"]).To(Equal(nsA))
		Expect(first["usage24h"].(map[string]any)["usdCost"]).To(BeNumerically("==", 0.25))
		reported := first["usage24h"].(map[string]any)["memberReported"].([]any)[0].(map[string]any)
		Expect(reported).To(And(HaveKeyWithValue("cluster", "eu"), HaveKeyWithValue("operator", "ThirdParty"), HaveKeyWithValue("tokensIn", BeNumerically("==", 9))))
		Expect(first["anomalies24h"]).To(BeNumerically("==", 2))

		By("the other namespace's agent is a 403 from the caller's own RBAC, not a 404")
		status, body = get(srv, "tok-"+viewer, "/api/v1/agents/"+nsB+"/beta")
		Expect(status).To(Equal(http.StatusForbidden))
		Expect(body["error"]).To(ContainSubstring("forbidden"))

		By("the detail joins conditions, sessions and anomalies")
		status, body = get(srv, "tok-"+viewer, "/api/v1/agents/"+nsA+"/"+agentA.Name)
		Expect(status).To(Equal(http.StatusOK))
		Expect(body["anomalies"].([]any)).To(HaveLen(2))
		Expect(body["anomalies"].([]any)[1].(map[string]any)["attribution"]).To(HaveKeyWithValue("tokens_out_per_call", 0.6))
		Expect(body["sessions"]).NotTo(BeNil())

		By("a caller with no roles sees nothing, and no error")
		nobody := uniqueName("nobody")
		tokens["tok-"+nobody] = &User{Name: nobody}
		status, body = get(srv, "tok-"+nobody, "/api/v1/agents")
		Expect(status).To(Equal(http.StatusOK))
		Expect(body["agents"]).To(BeEmpty())
	})

	It("records an approval decision under the authenticated user, only when their RBAC allows the status update", func() {
		ns := newNamespace()
		newAgent(ns, "gated")
		ar := &platformv1beta1.ApprovalRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ar-1", Namespace: ns},
			Spec: platformv1beta1.ApprovalRequestSpec{
				PolicyRef: "gate", AgentRef: "gated",
				Subject:   platformv1beta1.ApprovalSubject{Kind: "ToolCall", Tool: "deploy"},
				ExpiresAt: metav1.NewTime(time.Now().Add(time.Hour)),
			},
		}
		Expect(k8sClient.Create(ctx, ar)).To(Succeed())
		ar.Status.Phase = "Pending"
		Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

		reader, approver := uniqueName("reader"), uniqueName("approver")
		tokens["tok-"+reader] = &User{Name: reader}
		tokens["tok-"+approver] = &User{Name: approver}
		grant(ns, reader, []string{"approvalrequests", "managedagents"}, []string{"get", "list"})
		grant(ns, approver, []string{"approvalrequests", "managedagents"}, []string{"get", "list"})
		grant(ns, approver, []string{"approvalrequests/status"}, []string{"update", "patch"})
		srv := newServer(nil)
		DeferCleanup(srv.Close)

		By("both see the pending request in the inbox")
		status, body := get(srv, "tok-"+reader, "/api/v1/approvals?namespace="+ns)
		Expect(status).To(Equal(http.StatusOK))
		Expect(body["approvals"].([]any)).To(HaveLen(1))

		By("the reader may not decide")
		status, _ = post(srv, "tok-"+reader, "/api/v1/approvals/"+ns+"/ar-1/decision", `{"verdict":"Approve"}`)
		Expect(status).To(Equal(http.StatusForbidden))

		By("the approver's decision is attributed to them, whatever the body says")
		status, body = post(srv, "tok-"+approver, "/api/v1/approvals/"+ns+"/ar-1/decision", `{"verdict":"Approve","comment":"looks fine","by":"someone-else"}`)
		Expect(status).To(Equal(http.StatusOK), "%v", body)
		decisions := body["decisions"].([]any)
		Expect(decisions).To(HaveLen(1))
		Expect(decisions[0].(map[string]any)["by"]).To(Equal(approver))
		Expect(decisions[0].(map[string]any)["comment"]).To(Equal("looks fine"))

		got := &platformv1beta1.ApprovalRequest{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ar), got)).To(Succeed())
		Expect(got.Status.Decisions).To(HaveLen(1))
		Expect(got.Status.Decisions[0].By).To(Equal(approver))

		By("a second decision by the same user is refused")
		status, _ = post(srv, "tok-"+approver, "/api/v1/approvals/"+ns+"/ar-1/decision", `{"verdict":"Deny"}`)
		Expect(status).To(Equal(http.StatusConflict))

		By("an unknown verdict is a 400")
		status, _ = post(srv, "tok-"+approver, "/api/v1/approvals/"+ns+"/ar-1/decision", `{"verdict":"Maybe"}`)
		Expect(status).To(Equal(http.StatusBadRequest))
	})

	It("lists tenants as the caller with their agent counts and usage", func() {
		ns := newNamespace()
		tenant := &platformv1beta1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("acme")}, Spec: platformv1beta1.TenantSpec{}}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, tenant) })
		ma := newAgent(ns, "billed")
		ma.Spec.TenantRef = tenant.Name
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())

		auditor := uniqueName("auditor")
		tokens["tok-"+auditor] = &User{Name: auditor}
		grant(ns, auditor, []string{"managedagents", "agentcards"}, []string{"get", "list"})
		cr := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: uniqueName("tenants-reader")},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{platformv1beta1.GroupVersion.Group}, Resources: []string{"tenants"}, Verbs: []string{"get", "list"}}},
		}
		Expect(k8sClient.Create(ctx, cr)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cr) })
		crb := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: cr.Name},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: cr.Name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: auditor}},
		}
		Expect(k8sClient.Create(ctx, crb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, crb) })

		srv := newServer(&fakeStore{usage: map[string]metering.AgentUsage{tenant.Name: {USDCost: 3.5}}})
		DeferCleanup(srv.Close)
		status, body := get(srv, "tok-"+auditor, "/api/v1/tenants")
		Expect(status).To(Equal(http.StatusOK))
		var found map[string]any
		for _, t := range body["tenants"].([]any) {
			if m := t.(map[string]any); m["name"] == tenant.Name {
				found = m
			}
		}
		Expect(found).NotTo(BeNil())
		Expect(found["agents"]).To(BeNumerically("==", 1))
		Expect(found["usage24h"].(map[string]any)["usdCost"]).To(BeNumerically("==", 3.5))
	})

	It("serves the embedded console at /console/ and redirects the root there", func() {
		srv := newServer(nil)
		DeferCleanup(srv.Close)
		resp, err := http.Get(srv.URL + "/console/")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		resp2, err := http.Get(srv.URL + "/console/agents/x/y")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp2.Body.Close() }()
		Expect(resp2.StatusCode).To(Equal(http.StatusOK), "the app's own routes get index.html")
		noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp3, err := noRedirect.Get(srv.URL + "/")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp3.Body.Close() }()
		Expect(resp3.StatusCode).To(Equal(http.StatusFound))
		Expect(resp3.Header.Get("Location")).To(Equal("/console/"))
	})
})
