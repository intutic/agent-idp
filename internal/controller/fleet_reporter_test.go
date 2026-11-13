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
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/fleet"
	"github.com/intutic/agent-idp/pkg/metering"
)

// fixedHourly is a usage store holding the same hours for every agent.
type fixedHourly []metering.HourlyTotal

func (f fixedHourly) HourlyTotals(context.Context, string, time.Time, time.Time) ([]metering.HourlyTotal, error) {
	return f, nil
}

func TestFoldReport(t *testing.T) {
	ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "planner"}}
	now := metav1.NewTime(time.Unix(1_800_000_000, 0))
	report := &platformv1beta1.PlacedAgentReport{Spec: platformv1beta1.PlacedAgentReportSpec{
		AgentNamespace: "team", AgentName: "planner", ObservedGeneration: 4, OperatorVersion: "0.1.0", ReportTime: now,
		Conditions: []metav1.Condition{
			{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Waiting", Message: strings.Repeat("x", 5000)},
			{Type: "HarnessReady", Status: metav1.ConditionTrue, Reason: "Ok"},
		},
		Usage: []platformv1beta1.ReportedUsage{{BucketStart: now, Meter: "tokens_in", Value: resource.MustParse("42")}},
	}}
	var status platformv1beta1.ClusterPlacementStatus
	if usage := foldReport(&status, report, ma); len(usage) != 1 || usage[0].Value.Value() != 42 {
		t.Errorf("folded usage = %+v, want the report's one hour", usage)
	}
	if len(status.Conditions) != 2 || status.Conditions[0].Type != "HarnessReady" || status.Conditions[1].Type != "Ready" {
		t.Fatalf("conditions = %+v, want both, sorted by type", status.Conditions)
	}
	if n := len([]rune(status.Conditions[1].Message)); n != reportMessageLimit+1 {
		t.Errorf("a 5000-character message is cut to %d characters plus an ellipsis, got %d", reportMessageLimit, n)
	}
	if status.ObservedGeneration != 4 || status.OperatorVersion != "0.1.0" || !status.LastReportTime.Equal(&now) {
		t.Errorf("status = %+v", status)
	}
	if report.Spec.Conditions[0].Message != strings.Repeat("x", 5000) {
		t.Error("folding must not modify the report")
	}

	misfiled := report.DeepCopy()
	misfiled.Spec.AgentName = "someone-else"
	var other platformv1beta1.ClusterPlacementStatus
	if usage := foldReport(&other, misfiled, ma); usage != nil || other.Conditions != nil || other.LastReportTime != nil {
		t.Errorf("a report naming another agent must be ignored, got %+v", other)
	}
}

func TestReportedUsageOf(t *testing.T) {
	hour := time.Date(2026, 10, 23, 9, 0, 0, 0, time.UTC)
	got := reportedUsageOf([]metering.HourlyTotal{
		{Start: hour, Meter: metering.MeterUSDCost, Value: 0.000123},
		{Start: hour, Meter: metering.MeterTokensIn, Value: 1e9},
		{Start: hour, Meter: metering.MeterA2ACalls, Value: math.Inf(1)}, // dropped: not a number a Quantity holds
	})
	if len(got) != 2 || got[0].Value.String() != "123u" || got[1].Value.Value() != 1e9 || !got[0].BucketStart.Equal(&metav1.Time{Time: hour}) {
		t.Errorf("reported = %+v", got)
	}
	many := make([]metering.HourlyTotal, platformv1beta1.MaxReportedUsage+10)
	for i := range many {
		many[i] = metering.HourlyTotal{Start: hour, Meter: metering.MeterTokensIn, Value: float64(i)}
	}
	if got := reportedUsageOf(many); len(got) != platformv1beta1.MaxReportedUsage || got[0].Value.Value() != 10 {
		t.Errorf("kept %d, first %v; want the newest %d", len(got), got[0].Value, platformv1beta1.MaxReportedUsage)
	}
}

func TestPlacedAgentReportSpec(t *testing.T) {
	ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "planner"}}
	ma.Status.Phase = platformv1beta1.PhaseReady
	ma.Status.ObservedGeneration = 2
	for i := range 40 {
		ma.Status.Conditions = append(ma.Status.Conditions, metav1.Condition{Type: fmt.Sprintf("C%02d", i), Status: metav1.ConditionTrue, Reason: "Ok"})
	}
	spec := placedAgentReportSpec(ma, "1.2.3", time.Date(2026, 10, 21, 10, 0, 0, 999, time.UTC))
	if len(spec.Conditions) != 32 {
		t.Errorf("%d conditions reported, want the CRD's limit of 32", len(spec.Conditions))
	}
	if spec.AgentNamespace != "team" || spec.AgentName != "planner" || spec.Phase != "Ready" || spec.ObservedGeneration != 2 || spec.OperatorVersion != "1.2.3" {
		t.Errorf("spec = %+v", spec)
	}
	if spec.ReportTime.Nanosecond() != 0 {
		t.Error("the report time is whole seconds, as the API stores it")
	}
}

// hubSecretFor builds an OCM add-on hub kubeconfig Secret for the envtest API server, the way the
// klusterlet writes one: a kubeconfig naming tls.crt and tls.key, which sit beside it.
func hubSecretFor(namespace string) *corev1.Secret {
	kubeconfig := clientcmdapi.NewConfig()
	kubeconfig.Clusters["hub"] = &clientcmdapi.Cluster{Server: cfg.Host, CertificateAuthorityData: cfg.CAData}
	kubeconfig.AuthInfos["reporter"] = &clientcmdapi.AuthInfo{ClientCertificate: "tls.crt", ClientKey: "tls.key"}
	kubeconfig.Contexts["hub"] = &clientcmdapi.Context{Cluster: "hub", AuthInfo: "reporter"}
	kubeconfig.CurrentContext = "hub"
	raw, err := clientcmd.Write(*kubeconfig)
	Expect(err).NotTo(HaveOccurred())
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: fleet.ReporterHubKubeconfigSecret},
		Data:       map[string][]byte{"kubeconfig": raw, "tls.crt": cfg.CertData, "tls.key": cfg.KeyData},
	}
}

var _ = Describe("Fleet status reporter (Fleet v2 F3)", func() {
	It("waits for the add-on's registration, then reports a placed agent to its cluster namespace on the hub and withdraws the report when the agent goes", func() {
		Expect(cfg.CertData).NotTo(BeEmpty(), "envtest serves a client-certificate admin, as an add-on registration would")
		operatorNS := "spoke-system-" + randSuffix()
		clusterNS := "spoke-cluster-" + randSuffix()
		agentNS := "spoke-agents-" + randSuffix()
		for _, ns := range []string{operatorNS, clusterNS, agentNS} {
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		}
		ma := &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "placed", Namespace: agentNS, Labels: map[string]string{platformv1beta1.LabelPlacedByHub: "true"}},
			Spec: platformv1beta1.ManagedAgentSpec{
				Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model:   platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "mistral", Model: "m"},
			},
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		ma.Status.Phase = platformv1beta1.PhaseProvisioning
		meta.SetStatusCondition(&ma.Status.Conditions, metav1.Condition{Type: "HarnessReady", Status: metav1.ConditionFalse, Reason: "KagentNotInstalled", Message: "kagent is not installed here"})
		Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())

		hour := time.Now().UTC().Truncate(time.Hour)
		usage := fixedHourly{{Start: hour, Meter: metering.MeterTokensIn, Value: 12}, {Start: hour, Meter: metering.MeterUSDCost, Value: 0.25}}
		r := &FleetReporterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Namespace: operatorNS, Version: "test", Usage: usage}
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(ma)}
		reportKey := client.ObjectKey{Namespace: clusterNS, Name: fleet.WorkName(agentNS, ma.Name)}

		By("no registration yet: nothing is reported, and it checks again; the agent's own status carries its usage")
		res, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(30 * time.Second))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), ma)).To(Succeed())
		Expect(ma.Status.ReportedUsage).To(HaveLen(2))
		Expect(ma.Status.ReportedUsage[1].Value.String()).To(Equal("250m"))

		By("OCM writes the add-on's ConfigMap and hub kubeconfig: the agent is reported")
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: operatorNS, Name: fleet.ReporterConfigMap},
			Data:       map[string]string{"clusterName": clusterNS},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, hubSecretFor(operatorNS))).To(Succeed())
		res, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(reportInterval))
		report := &platformv1beta1.PlacedAgentReport{}
		Expect(k8sClient.Get(ctx, reportKey, report)).To(Succeed())
		Expect(report.Spec.AgentNamespace).To(Equal(agentNS))
		Expect(report.Spec.Phase).To(Equal("Provisioning"))
		Expect(report.Spec.OperatorVersion).To(Equal("test"))
		Expect(report.Spec.Conditions).To(ContainElement(HaveField("Reason", "KagentNotInstalled")))
		Expect(report.Spec.Usage).To(HaveLen(2))
		Expect(report.Spec.Usage[0].Value.Value()).To(Equal(int64(12)))

		By("a status change is reported on the next reconcile")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), ma)).To(Succeed())
		ma.Status.Phase = platformv1beta1.PhaseReady
		Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, reportKey, report)).To(Succeed())
		Expect(report.Spec.Phase).To(Equal("Ready"))

		By("the agent is withdrawn from the spoke: so is its report")
		Expect(k8sClient.Delete(ctx, ma)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), &platformv1beta1.ManagedAgent{}))
		}).Should(BeTrue())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, reportKey, report))).To(BeTrue())
	})
})

func TestBoundConditionsCapsTotalSize(t *testing.T) {
	in := make([]metav1.Condition, 0, 32)
	for i := range 32 {
		in = append(in, metav1.Condition{Type: fmt.Sprintf("C%02d", i), Status: metav1.ConditionTrue, Reason: "Ok", Message: strings.Repeat("m", 2000)})
	}
	out := boundConditions(in)
	size := 0
	for _, c := range out {
		size += len(c.Type) + len(c.Reason) + len(c.Message)
	}
	if len(out) == 0 || len(out) == 32 || size > reportBytesLimit {
		t.Errorf("kept %d conditions, %d bytes; want some, not all, within %d", len(out), size, reportBytesLimit)
	}
}

func TestMarkUnheard(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	member := func(name string, available metav1.ConditionStatus) platformv1beta1.FleetCluster {
		fc := platformv1beta1.FleetCluster{ObjectMeta: metav1.ObjectMeta{Name: name}}
		fc.Status.Conditions = []metav1.Condition{{Type: platformv1beta1.ConditionAvailable, Status: available, Reason: "Test"}}
		return fc
	}
	members := []platformv1beta1.FleetCluster{member("fresh", metav1.ConditionTrue), member("quiet", metav1.ConditionTrue), member("gone", metav1.ConditionUnknown)}
	at := func(age time.Duration) *metav1.Time { t := metav1.NewTime(now.Add(-age)); return &t }
	ready := func() []metav1.Condition {
		return []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "AgentReady", Message: "all good"}}
	}
	statuses := []platformv1beta1.ClusterPlacementStatus{
		{Cluster: "fresh", Ready: "True", LastReportTime: at(time.Minute), Conditions: ready()},
		{Cluster: "quiet", Ready: "True", LastReportTime: at(reportStaleAfter + time.Second), Conditions: ready()},
		{Cluster: "gone", Ready: "True", Conditions: ready()}, // Karmada: no report time
	}
	markUnheard(statuses, members, now)
	got := func(i int) string {
		c := statuses[i].Conditions[0]
		return string(c.Status) + "/" + c.Reason
	}
	if statuses[0].Ready == string(metav1.ConditionUnknown) || statuses[1].Ready != string(metav1.ConditionUnknown) || statuses[2].Ready != string(metav1.ConditionUnknown) {
		t.Errorf("an unheard cluster's ready is Unknown, a fresh one's untouched: %q %q %q", statuses[0].Ready, statuses[1].Ready, statuses[2].Ready)
	}
	if got(0) != "True/AgentReady" {
		t.Errorf("a fresh report is shown as reported: %s", got(0))
	}
	if got(1) != "Unknown/"+reasonReportStale || !strings.Contains(statuses[1].Conditions[0].Message, "last reported True/AgentReady: all good") {
		t.Errorf("a stale report is Unknown and keeps what it said: %+v", statuses[1].Conditions[0])
	}
	if got(2) != "Unknown/"+reasonClusterUnavailable {
		t.Errorf("an unavailable cluster's conditions are Unknown: %s", got(2))
	}
	before := statuses[1].Conditions[0].Message
	markUnheard(statuses, members, now)
	if statuses[1].Conditions[0].Message != before {
		t.Error("marking again must not stack prefixes")
	}
}

var _ = Describe("FleetReporter sandbox-classes claim", func() {
	It("claims the SandboxClasses Ready on this cluster, and '-' when none is", func() {
		r := &FleetReporterReconciler{Client: k8sClient}
		claimValue := func() string {
			GinkgoHelper()
			Expect(r.applySandboxClassesClaim(ctx)).To(Succeed())
			claim := &unstructured.Unstructured{}
			claim.SetGroupVersionKind(fleet.ClusterClaimGVK)
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: fleet.SandboxClassesClaim}, claim)).To(Succeed())
			v, _, _ := unstructured.NestedString(claim.Object, "spec", "value")
			return v
		}
		DeferCleanup(func() {
			claim := &unstructured.Unstructured{}
			claim.SetGroupVersionKind(fleet.ClusterClaimGVK)
			claim.SetName(fleet.SandboxClassesClaim)
			_ = k8sClient.Delete(ctx, claim)
		})
		Expect(claimValue()).To(Equal("-"))

		suffix := randSuffix()
		for i, name := range []string{"rep-ready-" + suffix, "rep-down-" + suffix} {
			class := &platformv1beta1.SandboxClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1beta1.SandboxClassSpec{
				Provider: platformv1beta1.SandboxProviderAgentSandbox, AgentSandbox: &platformv1beta1.SandboxClassAgentSandbox{RuntimeClassName: "gvisor"}}}
			Expect(k8sClient.Create(ctx, class)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
			status := metav1.ConditionTrue
			if i == 1 {
				status = metav1.ConditionFalse
			}
			class.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: status, Reason: "Test",
				ObservedGeneration: class.Generation, LastTransitionTime: metav1.Now()}}
			class.Status.ObservedGeneration = class.Generation
			Expect(k8sClient.Status().Update(ctx, class)).To(Succeed())
		}
		Expect(claimValue()).To(Equal("rep-ready-" + suffix))

		ready := &platformv1beta1.SandboxClass{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "rep-ready-" + suffix}, ready)).To(Succeed())
		ready.Spec.AgentSandbox.RuntimeClassName = "edited"
		Expect(k8sClient.Update(ctx, ready)).To(Succeed())
		Expect(claimValue()).To(Equal("-"), "a class edited since its last check is no longer claimed")
	})

	It("continues a long list in numbered claims and deletes them when it shrinks", func() {
		r := &FleetReporterReconciler{Client: k8sClient}
		suffix := randSuffix()
		classes := make([]*platformv1beta1.SandboxClass, 0, 40)
		for i := range 40 {
			class := &platformv1beta1.SandboxClass{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("rep-long-%02d-%s-%s", i, suffix, strings.Repeat("x", 18))},
				Spec: platformv1beta1.SandboxClassSpec{Provider: platformv1beta1.SandboxProviderAgentSandbox,
					AgentSandbox: &platformv1beta1.SandboxClassAgentSandbox{RuntimeClassName: "gvisor"}}}
			Expect(k8sClient.Create(ctx, class)).To(Succeed())
			class.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Test",
				ObservedGeneration: class.Generation, LastTransitionTime: metav1.Now()}}
			class.Status.ObservedGeneration = class.Generation
			Expect(k8sClient.Status().Update(ctx, class)).To(Succeed())
			classes = append(classes, class)
		}
		claims := func() map[string]string {
			GinkgoHelper()
			Expect(r.applySandboxClassesClaim(ctx)).To(Succeed())
			out := map[string]string{}
			for i := range fleet.MaxSandboxClassesClaims {
				claim := &unstructured.Unstructured{}
				claim.SetGroupVersionKind(fleet.ClusterClaimGVK)
				if k8sClient.Get(ctx, client.ObjectKey{Name: fleet.SandboxClassesClaimName(i)}, claim) == nil {
					out[fleet.SandboxClassesClaimName(i)], _, _ = unstructured.NestedString(claim.Object, "spec", "value")
				}
			}
			return out
		}
		DeferCleanup(func() {
			for i := range fleet.MaxSandboxClassesClaims {
				claim := &unstructured.Unstructured{}
				claim.SetGroupVersionKind(fleet.ClusterClaimGVK)
				claim.SetName(fleet.SandboxClassesClaimName(i))
				_ = k8sClient.Delete(ctx, claim)
			}
		})
		got, _, complete := fleet.ParseSandboxClassesClaims(claims())
		Expect(complete).To(BeTrue())
		for _, c := range classes {
			Expect(got).To(ContainElement(c.Name))
		}
		Expect(claims()).To(HaveKey(fleet.SandboxClassesClaimName(1)))

		for _, c := range classes {
			Expect(k8sClient.Delete(ctx, c)).To(Succeed())
		}
		Eventually(claims).Should(Equal(map[string]string{fleet.SandboxClassesClaim: "-"}))
	})
})
