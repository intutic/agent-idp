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
