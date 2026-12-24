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
	"errors"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/fleet"
)

var _ = Describe("FleetReporter efficiency reports", func() {
	// The envtest API server is the hub; the member's own reports are only ever in memory.
	var (
		r       *FleetReporterReconciler
		cluster string
	)
	BeforeEach(func(ctx SpecContext) {
		cluster = "effr-member-" + randSuffix()
		r = &FleetReporterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Namespace: "effr-spoke-" + randSuffix()}
		for _, ns := range []string{cluster, r.Namespace} {
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		}
	})
	register := func(ctx context.Context) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: fleet.ReporterConfigMap},
			Data: map[string]string{"clusterName": cluster}})).To(Succeed())
		Expect(k8sClient.Create(ctx, hubSecretFor(r.Namespace))).To(Succeed())
	}
	// local is a member's own report about one object, with one finding and one candidate.
	local := func(kind, namespace, name string) platformv1beta1.EfficiencyReport {
		at := metav1.NewTime(time.Now().Add(-time.Hour)).Rfc3339Copy()
		return platformv1beta1.EfficiencyReport{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: strings.ToLower(kind) + "-" + name, UID: "local", ResourceVersion: "7",
				Labels:          map[string]string{platformv1beta1.LabelOwnerKind: kind, platformv1beta1.LabelOwnerName: name, platformv1beta1.LabelTenant: "globex"},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "platform.agentidp.io/v1beta1", Kind: kind, Name: name, UID: "owner"}}},
			Spec: platformv1beta1.EfficiencyReportSpec{TargetRef: platformv1beta1.EfficiencyTargetRef{Kind: kind, Namespace: namespace, Name: name}},
			Status: platformv1beta1.EfficiencyReportStatus{
				CostSource: platformv1beta1.CostSourceNone,
				Findings: []platformv1beta1.EfficiencyFinding{{Type: platformv1beta1.FindingIdlePool, Summary: "idle", Confidence: platformv1beta1.ConfidenceHigh,
					Window: metav1.Duration{Duration: time.Hour}, FirstObserved: at}},
				Candidates: []platformv1beta1.EfficiencyCandidate{{Type: platformv1beta1.FindingIdlePool, Key: "k", Since: at}},
				Conditions: []metav1.Condition{{Type: platformv1beta1.ConditionEvaluated, Status: metav1.ConditionTrue, Reason: "Evaluated", LastTransitionTime: at}},
			}}
	}
	hubWith := func(funcs interceptor.Funcs) client.Client {
		GinkgoHelper()
		base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		return interceptor.NewClient(base, funcs)
	}
	onHub := func(ctx context.Context) map[string]platformv1beta1.EfficiencyReport {
		GinkgoHelper()
		var list platformv1beta1.EfficiencyReportList
		Expect(k8sClient.List(ctx, &list, client.InNamespace(cluster))).To(Succeed())
		out := map[string]platformv1beta1.EfficiencyReport{}
		for _, item := range list.Items {
			out[item.Name] = item
		}
		return out
	}

	It("waits for the registration, then keeps a copy of each report, and writes only what changed", func(ctx SpecContext) {
		pool, inventory := local("ModelPool", "team-a", "qwen"), local("PlatformInventory", "", "cluster")
		reports := []platformv1beta1.EfficiencyReport{pool, inventory}
		Expect(r.MirrorEfficiencyReports(ctx, reports)).To(Succeed(), "a member without a hub has nobody to tell")
		Expect(onHub(ctx)).To(BeEmpty())

		register(ctx)
		Expect(r.MirrorEfficiencyReports(ctx, reports)).To(Succeed())
		first := onHub(ctx)
		Expect(first).To(And(HaveLen(2), HaveKey("platforminventory-cluster")))
		got := first["modelpool-team-a-qwen"]
		Expect(got.Spec).To(Equal(platformv1beta1.EfficiencyReportSpec{Cluster: cluster, TargetRef: pool.Spec.TargetRef}))
		Expect(got.Status.Findings).To(HaveLen(1))
		Expect(got.Status.Conditions).To(HaveLen(1))
		Expect(got.Status.Candidates).To(BeEmpty(), "they are the member's own clocks")
		Expect(got.OwnerReferences).To(BeEmpty(), "the owner is in another cluster")
		Expect(got.Labels).To(Equal(map[string]string{platformv1beta1.LabelOwnerKind: "ModelPool", platformv1beta1.LabelOwnerName: "qwen"}),
			"a member does not say whose tenant a report on the hub is")
		Expect(reports[0].Status.Candidates).To(HaveLen(1), "the member's own report is not changed")

		hub := r.hub
		r.hub = hubWith(interceptor.Funcs{SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return errors.New("written again")
		}})
		Expect(r.MirrorEfficiencyReports(ctx, reports)).To(Succeed())
		r.hub = hub

		reports[0].Status.Findings = nil
		Expect(r.MirrorEfficiencyReports(ctx, reports)).To(Succeed())
		Expect(onHub(ctx)["modelpool-team-a-qwen"].Status.Findings).To(BeEmpty())
		Expect(onHub(ctx)["platforminventory-cluster"].ResourceVersion).To(Equal(first["platforminventory-cluster"].ResourceVersion))
	})

	It("removes the copy of a report that is gone, and no report of the hub's own", func(ctx SpecContext) {
		register(ctx)
		hubs := local("ModelPool", cluster, "hubs")
		hubs.UID, hubs.ResourceVersion, hubs.OwnerReferences = "", "", nil
		Expect(k8sClient.Create(ctx, &hubs)).To(Succeed())
		Expect(r.MirrorEfficiencyReports(ctx, []platformv1beta1.EfficiencyReport{local("ModelPool", "a", "one"), local("ModelPool", "a", "two")})).To(Succeed())
		Expect(onHub(ctx)).To(HaveLen(3))
		Expect(r.MirrorEfficiencyReports(ctx, []platformv1beta1.EfficiencyReport{local("ModelPool", "a", "two")})).To(Succeed())
		Expect(onHub(ctx)).To(And(HaveLen(2), HaveKey("modelpool-a-two"), HaveKey("modelpool-hubs")))
	})

	It("replaces the copy when its name comes to mean another target", func(ctx SpecContext) {
		register(ctx)
		for _, report := range []platformv1beta1.EfficiencyReport{local("ModelPool", "a-b", "c"), local("ModelPool", "a", "b-c")} {
			Expect(r.MirrorEfficiencyReports(ctx, []platformv1beta1.EfficiencyReport{report})).To(Succeed())
			Expect(onHub(ctx)).To(HaveLen(1))
			Expect(onHub(ctx)["modelpool-a-b-c"].Spec.TargetRef).To(Equal(report.Spec.TargetRef))
		}
	})

	It("stops at the first report when the hub goes away", func(ctx SpecContext) {
		register(ctx)
		Expect(r.MirrorEfficiencyReports(ctx, nil)).To(Succeed())
		tried := 0
		r.hub = hubWith(interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			tried++
			return errors.New("connection refused")
		}})
		reports := []platformv1beta1.EfficiencyReport{local("ModelPool", "a", "one"), local("ModelPool", "a", "two")}
		Expect(r.MirrorEfficiencyReports(ctx, reports)).To(MatchError(ContainSubstring("connection refused")))
		Expect(tried).To(Equal(1))
	})

	It("copies the rest when the hub refuses one, and says which", func(ctx SpecContext) {
		register(ctx)
		refused := local("ModelPool", "a", "refused")
		refused.Status.Findings[0].Summary = strings.Repeat("x", 100_000)
		err := r.MirrorEfficiencyReports(ctx, []platformv1beta1.EfficiencyReport{refused, local("ModelPool", "a", "taken")})
		Expect(err).To(MatchError(ContainSubstring("modelpool-a-refused")))
		Expect(onHub(ctx)["modelpool-a-taken"].Status.Findings).To(HaveLen(1))
	})

	It("tells apart two targets whose names join or shorten to the same one", func(ctx SpecContext) {
		register(ctx)
		long := strings.Repeat("a", 245)
		reports := []platformv1beta1.EfficiencyReport{
			local("ModelPool", "a-b", "c"), local("ModelPool", "a", "b-c"),
			local("ModelPool", "team", long+"-one"), local("ModelPool", "team", long+"-two"),
			local("ModelPool", "team", strings.Repeat("a", 220)+"."+strings.Repeat("b", 30)), // cut right after its dot
		}
		for i := range reports {
			reports[i].Labels[platformv1beta1.LabelOwnerName] = "short" // a label's value has at most 63 characters
		}
		for range 2 {
			Expect(r.MirrorEfficiencyReports(ctx, reports)).To(Succeed())
			targets := map[platformv1beta1.EfficiencyTargetRef]bool{}
			for name, report := range onHub(ctx) {
				Expect(len(name)).To(BeNumerically("<=", 253))
				targets[report.Spec.TargetRef] = true
			}
			Expect(targets).To(HaveLen(len(reports)))
		}
	})
})

var _ = Describe("Efficiency reports of agents on Karmada members", func() {
	// said is what a member's status says of its report about the agent.
	said := func(findings ...platformv1beta1.EfficiencyFindingType) *platformv1beta1.EfficiencyReportStatus {
		at := metav1.NewTime(time.Now().Add(-time.Hour)).Rfc3339Copy()
		st := &platformv1beta1.EfficiencyReportStatus{CostSource: platformv1beta1.CostSourceNone,
			Conditions: []metav1.Condition{{Type: platformv1beta1.ConditionEvaluated, Status: metav1.ConditionTrue, Reason: "Evaluated", LastTransitionTime: at}}}
		for _, f := range findings {
			st.Findings = append(st.Findings, platformv1beta1.EfficiencyFinding{Type: f, Summary: "idle", Confidence: platformv1beta1.ConfidenceHigh,
				Window: metav1.Duration{Duration: time.Hour}, FirstObserved: at})
		}
		return st
	}
	newAgent := func(ctx context.Context, labels map[string]string) *platformv1beta1.ManagedAgent {
		GinkgoHelper()
		ns := "effr-karmada-" + randSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "planner", Labels: labels},
			Spec: platformv1beta1.ManagedAgentSpec{Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model: platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "mistral", Model: "m"}}}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		return ma
	}

	It("puts a member's report about a placed agent in that agent's status, where Karmada carries it from", func(ctx SpecContext) {
		ma := newAgent(ctx, map[string]string{platformv1beta1.LabelPlacedByHub: "true"})
		r := &FleetReporterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Namespace: "effr-no-hub"}
		reconciled := func() *platformv1beta1.EfficiencyReportStatus {
			GinkgoHelper()
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ma)})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), ma)).To(Succeed())
			return ma.Status.ReportedEfficiency
		}
		Expect(reconciled()).To(BeNil(), "the member does not judge")

		report := &platformv1beta1.EfficiencyReport{ObjectMeta: metav1.ObjectMeta{Namespace: ma.Namespace, Name: "managedagent-planner"},
			Spec: platformv1beta1.EfficiencyReportSpec{TargetRef: platformv1beta1.EfficiencyTargetRef{Kind: "ManagedAgent", Namespace: ma.Namespace, Name: ma.Name}}}
		Expect(k8sClient.Create(ctx, report)).To(Succeed())
		report.Status = *said(platformv1beta1.FindingIdleSandboxTime)
		report.Status.Candidates = []platformv1beta1.EfficiencyCandidate{{Type: platformv1beta1.FindingIdleWarmPool, Key: "k", Since: metav1.Now()}}
		Expect(k8sClient.Status().Update(ctx, report)).To(Succeed())
		got := reconciled()
		Expect(got.Findings).To(ConsistOf(HaveField("Type", platformv1beta1.FindingIdleSandboxTime)))
		Expect(got.Candidates).To(BeEmpty(), "they are the member's own clocks")

		Expect(k8sClient.Delete(ctx, report)).To(Succeed())
		Expect(reconciled()).To(BeNil())
	})

	It("keeps a report on the hub for each cluster that has one, beside the agent, and removes the others", func(ctx SpecContext) {
		ma := newAgent(ctx, nil)
		r := &ManagedAgentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		onHub := func() map[string]platformv1beta1.EfficiencyReport {
			GinkgoHelper()
			var list platformv1beta1.EfficiencyReportList
			Expect(k8sClient.List(ctx, &list, client.InNamespace(ma.Namespace))).To(Succeed())
			out := map[string]platformv1beta1.EfficiencyReport{}
			for _, item := range list.Items {
				out[item.Name] = item
			}
			return out
		}
		other := &platformv1beta1.EfficiencyReport{ObjectMeta: metav1.ObjectMeta{Namespace: ma.Namespace, Name: "mirrored",
			Labels: map[string]string{platformv1beta1.LabelOwnerKind: "ManagedAgent", platformv1beta1.LabelOwnerName: ma.Name}},
			Spec: platformv1beta1.EfficiencyReportSpec{Cluster: "ocm", TargetRef: platformv1beta1.EfficiencyTargetRef{Kind: "ManagedAgent", Namespace: ma.Namespace, Name: ma.Name}}}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())

		Expect(r.storeMemberEfficiency(ctx, ma, map[string]*platformv1beta1.EfficiencyReportStatus{
			"ch": said(platformv1beta1.FindingIdleSandboxTime), "us": said(), "eu": nil})).To(Succeed())
		got := onHub()
		Expect(got).To(And(HaveLen(3), HaveKey("mirrored"), HaveKey("managedagent-planner.us")))
		ch := got["managedagent-planner.ch"]
		Expect(ch.Spec).To(Equal(platformv1beta1.EfficiencyReportSpec{Cluster: "ch",
			TargetRef: platformv1beta1.EfficiencyTargetRef{Kind: "ManagedAgent", Namespace: ma.Namespace, Name: ma.Name}}))
		Expect(ch.Status.Findings).To(HaveLen(1))
		Expect(ch.OwnerReferences).To(ConsistOf(HaveField("UID", ma.UID)), "it goes with the agent")

		Expect(r.storeMemberEfficiency(ctx, ma, map[string]*platformv1beta1.EfficiencyReportStatus{"us": said()})).To(Succeed())
		Expect(onHub()).To(And(HaveLen(2), HaveKey("mirrored"), HaveKey("managedagent-planner.us")), "the agent left ch")
		Expect(onHub()["managedagent-planner.us"].ResourceVersion).To(Equal(got["managedagent-planner.us"].ResourceVersion), "nothing changed")

		bad := said(platformv1beta1.FindingIdleSandboxTime)
		bad.Findings[0].Summary = strings.Repeat("x", 301)
		Expect(r.storeMemberEfficiency(ctx, ma, map[string]*platformv1beta1.EfficiencyReportStatus{"us": bad})).NotTo(Succeed(), "the hub's own schema bounds a member's word")
	})
})
