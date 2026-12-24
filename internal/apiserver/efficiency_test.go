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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

var _ = Describe("The efficiency route", func() {
	var srv *httptest.Server

	// list asks as user, whose bearer token is their name.
	list := func(user, query string) (int, []EfficiencySummary) {
		GinkgoHelper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/efficiency"+query, nil)
		Expect(err).NotTo(HaveOccurred())
		if user != "" {
			req.Header.Set("Authorization", "Bearer "+user)
		}
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		var body struct {
			Reports []EfficiencySummary `json:"reports"`
		}
		Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
		return resp.StatusCode, body.Reports
	}
	names := func(reports []EfficiencySummary) []string {
		out := make([]string, 0, len(reports))
		for _, r := range reports {
			out = append(out, r.Name)
		}
		return out
	}
	newNamespace := func() string {
		GinkgoHelper()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: uniqueName("effr")}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		return ns.Name
	}
	// newReport stores a report; savings is empty for one that has none.
	newReport := func(ns, name, savings string, change func(*platformv1beta1.EfficiencyReport)) {
		GinkgoHelper()
		r := &platformv1beta1.EfficiencyReport{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec: platformv1beta1.EfficiencyReportSpec{TargetRef: platformv1beta1.EfficiencyTargetRef{Kind: "ModelPool", Namespace: ns, Name: name}}}
		if change != nil {
			change(r)
		}
		status := r.Status
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		r.Status = status
		if savings != "" {
			r.Status.CostSource = platformv1beta1.CostSourceOpenCost
			r.Status.MonthlyCost = ptr.To(resource.MustParse("730"))
			r.Status.CostPerMillionTokens = ptr.To(resource.MustParse("500m"))
			r.Status.MonthlySavings = ptr.To(resource.MustParse(savings))
			r.Status.Findings = []platformv1beta1.EfficiencyFinding{{Type: platformv1beta1.FindingIdlePool, Summary: "Idle", Confidence: platformv1beta1.ConfidenceHigh,
				Window: metav1.Duration{Duration: 24 * time.Hour}, FirstObserved: metav1.Now(), Patch: `{"spec":{}}`,
				Evidence: []platformv1beta1.EfficiencyEvidence{{Name: "requests", Value: "0"}}}}
		}
		if len(r.Status.Conditions) == 0 {
			r.Status.Conditions = []metav1.Condition{{Type: platformv1beta1.ConditionEvaluated, Status: metav1.ConditionTrue, Reason: "Evaluated", LastTransitionTime: metav1.Now()}}
		}
		Expect(k8sClient.Status().Update(ctx, r)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, r)).To(Succeed()) })
	}
	// viewer is a new user who may list resources in ns.
	viewer := func(ns string, resources ...string) string {
		GinkgoHelper()
		user := uniqueName("effr-viewer")
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: user, Namespace: ns},
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{platformv1beta1.GroupVersion.Group}, Resources: resources, Verbs: []string{"get", "list"}}}}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: user, Namespace: ns},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: user},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: user}}})).To(Succeed())
		return user
	}

	BeforeEach(func() {
		httpClient, err := rest.HTTPClientFor(cfg)
		Expect(err).NotTo(HaveOccurred())
		mapper, err := apiutil.NewDynamicRESTMapper(cfg, httpClient)
		Expect(err).NotTo(HaveOccurred())
		s := &Server{Config: cfg, Scheme: scheme.Scheme, Mapper: mapper,
			Authenticate: func(_ context.Context, token string) (*User, error) {
				switch token {
				case "":
					return nil, errors.New("no token")
				case "admin":
					return &User{Name: "admin", Groups: []string{"system:masters"}}, nil
				}
				return &User{Name: token}, nil
			}}
		srv = httptest.NewServer(s.Handler())
		DeferCleanup(srv.Close)
	})

	It("lists the largest savings first, equal ones by name, and those with none last", func() {
		ns := newNamespace()
		newReport(ns, "none", "", nil)
		newReport(ns, "small", "900m", nil)
		newReport(ns, "b", "1k", nil)
		newReport(ns, "a", "1k", nil)

		status, reports := list("admin", "?namespace="+ns)
		Expect(status).To(Equal(http.StatusOK))
		Expect(names(reports)).To(Equal([]string{"a", "b", "small", "none"}))
		a := reports[0]
		Expect(a.Namespace).To(Equal(ns))
		Expect(a.Target).To(Equal(platformv1beta1.EfficiencyTargetRef{Kind: "ModelPool", Namespace: ns, Name: "a"}))
		Expect([]string{a.Cluster, a.Operator, a.Reason}).To(Equal([]string{"", "", ""}))
		Expect(a.Evaluated).To(BeTrue())
		Expect(a.CostSource).To(Equal(platformv1beta1.CostSourceOpenCost))
		Expect([]string{a.MonthlyCost.String(), a.MonthlySavings.String(), a.CostPerMillionTokens.String()}).To(Equal([]string{"730", "1k", "500m"}))
		Expect(a.Findings).To(HaveLen(1))
		Expect(a.Findings[0].Patch).To(Equal(`{"spec":{}}`))
		Expect(a.Findings[0].Evidence).To(HaveLen(1))
	})

	It("says why a report was not evaluated", func() {
		ns := newNamespace()
		newReport(ns, "young", "", func(r *platformv1beta1.EfficiencyReport) {
			r.Status.Conditions = []metav1.Condition{{Type: platformv1beta1.ConditionEvaluated, Status: metav1.ConditionFalse,
				Reason: platformv1beta1.ReasonWindowNotElapsed, LastTransitionTime: metav1.Now()}}
		})
		_, reports := list("admin", "?namespace="+ns)
		Expect(reports).To(HaveLen(1))
		Expect(reports[0].Evaluated).To(BeFalse())
		Expect(reports[0].Reason).To(Equal(platformv1beta1.ReasonWindowNotElapsed))
	})

	It("shows a caller the reports in the namespaces their RBAC lets them list, and 401s without a token", func() {
		mine, other := newNamespace(), newNamespace()
		newReport(mine, "mine", "10", nil)
		newReport(other, "other", "10", nil)

		user := viewer(mine, "managedagents", "efficiencyreports")
		status, reports := list(user, "")
		Expect(status).To(Equal(http.StatusOK))
		Expect(names(reports)).To(Equal([]string{"mine"}))
		status, _ = list(user, "?namespace="+other)
		Expect(status).To(Equal(http.StatusForbidden))

		By("a role from before the reports existed is told so, instead of seeing an empty list")
		status, _ = list(viewer(mine, "managedagents"), "")
		Expect(status).To(Equal(http.StatusForbidden))

		status, reports = list(uniqueName("effr-nobody"), "")
		Expect(status).To(Equal(http.StatusOK))
		Expect(reports).To(BeEmpty())
		status, _ = list("", "")
		Expect(status).To(Equal(http.StatusUnauthorized))
	})

	It("names a member's cluster and operator from the hub's record, whatever the member wrote", func() {
		for name, operator := range map[string]string{"east": platformv1beta1.FleetClusterOperatorThirdParty, "west": platformv1beta1.FleetClusterOperatorPlatform} {
			fc := &platformv1beta1.FleetCluster{ObjectMeta: metav1.ObjectMeta{Name: "effr-" + name},
				Spec: platformv1beta1.FleetClusterSpec{Operator: operator,
					Backend: platformv1beta1.FleetClusterBackend{OCM: &platformv1beta1.FleetClusterOCM{ManagedCluster: name}}}}
			Expect(k8sClient.Create(ctx, fc)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, fc)).To(Succeed()) })
		}
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "east"}})).To(Succeed())
		claims := func(cluster string) func(*platformv1beta1.EfficiencyReport) {
			return func(r *platformv1beta1.EfficiencyReport) { r.Spec.Cluster = cluster }
		}
		newReport("east", "honest", "3", claims("effr-east"))
		newReport("east", "impostor", "2", claims("effr-west"))
		newReport("east", "silent", "1", nil)
		unknown := newNamespace()
		newReport(unknown, "unrecorded", "1", claims("effr-west"))

		// The caller may not read FleetClusters; the names are the hub's to give.
		status, reports := list(viewer("east", "managedagents", "efficiencyreports"), "")
		Expect(status).To(Equal(http.StatusOK))
		Expect(names(reports)).To(Equal([]string{"honest", "impostor", "silent"}))
		for _, r := range reports {
			Expect([]string{r.Cluster, r.Operator}).To(Equal([]string{"effr-east", "ThirdParty"}), r.Name)
		}
		By("a Karmada member's report lies beside the agent it is about: its cluster names the record")
		kc := &platformv1beta1.FleetCluster{ObjectMeta: metav1.ObjectMeta{Name: "effr-ch"},
			Spec: platformv1beta1.FleetClusterSpec{Operator: platformv1beta1.FleetClusterOperatorThirdParty,
				Backend: platformv1beta1.FleetClusterBackend{Karmada: &platformv1beta1.FleetClusterKarmada{Cluster: "k-ch", UID: "u"}}}}
		Expect(k8sClient.Create(ctx, kc)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, kc)).To(Succeed()) })
		agents := newNamespace()
		newReport(agents, "planner", "1", claims("effr-ch"))
		newReport("east", "as-karmada", "0", claims("effr-ch"))
		_, reports = list("admin", "?namespace=east")
		Expect(reports).To(HaveEach(HaveField("Cluster", "effr-east")))
		_, reports = list("admin", "?namespace="+agents)
		Expect([]string{reports[0].Cluster, reports[0].Operator}).To(Equal([]string{"effr-ch", "ThirdParty"}))

		_, reports = list("admin", "?namespace="+unknown)
		Expect([]string{reports[0].Cluster, reports[0].Operator}).To(Equal([]string{"effr-west", ""}), "no record: the member's word, and no operator")
	})
})
