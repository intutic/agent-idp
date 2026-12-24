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
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/efficiency"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/sandbox"
)

// fakeEfficiencyUsage records the same usage for every agent.
type fakeEfficiencyUsage struct {
	seconds  int64
	active   int // buckets with a call; there is one more without
	err      error
	asked    []string
	deadline time.Duration // the longest any call was given
}

func (f *fakeEfficiencyUsage) note(ctx context.Context, format string, args ...any) {
	f.asked = append(f.asked, fmt.Sprintf(format, args...))
	left := time.Duration(1<<63 - 1)
	if d, ok := ctx.Deadline(); ok {
		left = time.Until(d)
	}
	f.deadline = max(f.deadline, left)
}

func (f *fakeEfficiencyUsage) SumByAgentSince(ctx context.Context, agent string, since time.Time) (metering.AgentUsage, error) {
	f.note(ctx, "sum %s %d", agent, since.Unix())
	return metering.AgentUsage{SandboxSeconds: f.seconds}, f.err
}

func (f *fakeEfficiencyUsage) Buckets(ctx context.Context, agent string, from, to time.Time, width time.Duration) ([]metering.Bucket, error) {
	f.note(ctx, "buckets %s %d %d %s", agent, from.Unix(), to.Unix(), width)
	out := make([]metering.Bucket, f.active, f.active+1)
	for i := range out {
		out[i].Calls = 3
	}
	return append(out, metering.Bucket{Tokens: 5}), f.err
}

// collectorSpec is an evaluator over fake sources, at a fixed time, and a namespace to put targets in.
type collectorSpec struct {
	*EfficiencyEvaluator
	sources *fakeEfficiencySources
	ns      string
	now     time.Time
}

func newCollectorSpec(ctx context.Context) *collectorSpec {
	GinkgoHelper()
	t := &collectorSpec{ns: "effr-" + randSuffix(), now: time.Now().Truncate(time.Second),
		sources: &fakeEfficiencySources{util: map[string]map[string]float64{}, costs: map[string]efficiency.Cost{}}}
	t.EfficiencyEvaluator = &EfficiencyEvaluator{
		Client: k8sClient, Reader: k8sClient, Recorder: record.NewFakeRecorder(100), Namespace: testDefaultNamespace,
		Settings:    EfficiencySettings{Enabled: true, Interval: time.Minute, IdleWindow: testDay, SizingWindow: 7 * testDay, CostProvider: "opencost"},
		Utilization: t.sources, Costs: t.sources, Now: func() time.Time { return t.now },
	}
	Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: t.ns}})).To(Succeed())
	return t
}

// report is the report called name, nil when there is none.
func (t *collectorSpec) report(ctx context.Context, name string) *platformv1beta1.EfficiencyReport {
	GinkgoHelper()
	r := &platformv1beta1.EfficiencyReport{}
	err := k8sClient.Get(ctx, client.ObjectKey{Namespace: t.ns, Name: name}, r)
	if apierrors.IsNotFound(err) {
		return nil
	}
	Expect(err).NotTo(HaveOccurred())
	return r
}

// reason is why the target of the report called name was not judged, "Evaluated" when it was.
func (t *collectorSpec) reason(ctx context.Context, name string) string {
	GinkgoHelper()
	r := t.report(ctx, name)
	Expect(r).NotTo(BeNil())
	return apimeta.FindStatusCondition(r.Status.Conditions, platformv1beta1.ConditionEvaluated).Reason
}

// ready is the Ready condition of something that has been so for 30 days.
func (t *collectorSpec) ready() []metav1.Condition {
	return []metav1.Condition{{Type: platformv1beta1.ConditionReady, Status: metav1.ConditionTrue, Reason: "Ready",
		LastTransitionTime: metav1.NewTime(t.now.Add(-30 * testDay))}}
}

func (t *collectorSpec) pod(ctx context.Context, name string, labels map[string]string) {
	GinkgoHelper()
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: t.ns, Labels: labels},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "i"}}}}
	Expect(k8sClient.Create(ctx, p)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, p, client.GracePeriodSeconds(0)) })
}

// readyAgent is an agent with a sandbox that has worked for 30 days.
func (t *collectorSpec) readyAgent(ctx context.Context, name string, sb platformv1beta1.SandboxSpec, change ...func(*platformv1beta1.ManagedAgent)) *platformv1beta1.ManagedAgent {
	GinkgoHelper()
	ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: t.ns},
		Spec: platformv1beta1.ManagedAgentSpec{TenantRef: "globex", Sandbox: sb, Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
			Model: platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "m"}}}
	for _, f := range change {
		f(ma)
	}
	Expect(k8sClient.Create(ctx, ma)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, ma) })
	// The sandbox was replaced a minute ago, at its idle timeout, and the agent's Ready with it.
	for _, c := range requiredConditionTypes(ma) {
		apimeta.SetStatusCondition(&ma.Status.Conditions, metav1.Condition{Type: c, Status: metav1.ConditionTrue, Reason: "Reconciled", LastTransitionTime: metav1.NewTime(t.now.Add(-30 * testDay))})
	}
	for _, c := range []string{platformv1beta1.ConditionSandboxReady, platformv1beta1.ConditionReady} {
		apimeta.SetStatusCondition(&ma.Status.Conditions, metav1.Condition{Type: c, Status: metav1.ConditionFalse, Reason: "SandboxClaimNotReady", LastTransitionTime: metav1.NewTime(t.now.Add(-time.Minute))})
	}
	Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())
	return ma
}

var _ = Describe("EfficiencyEvaluator on sandboxed agents", func() {
	var t *collectorSpec
	BeforeEach(func(ctx SpecContext) { t = newCollectorSpec(ctx) })

	newAgent := func(ctx context.Context, name string, sb platformv1beta1.SandboxSpec, change ...func(*platformv1beta1.ManagedAgent)) *platformv1beta1.ManagedAgent {
		GinkgoHelper()
		return t.readyAgent(ctx, name, sb, change...)
	}

	It("judges a sandbox by the hours it ran and the hours it was used", func(ctx SpecContext) {
		// 30 hours of sandbox and 12 five-minute buckets with a call: one hour of use.
		store := &fakeEfficiencyUsage{seconds: 30 * 3600, active: 12}
		t.Usage = store
		idler := newAgent(ctx, "idler", platformv1beta1.SandboxSpec{Enabled: ptr.To(true)})
		// Written out, a zero is stored; left out, the API server fills in the default.
		Expect(k8sClient.Patch(ctx, idler, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"sandbox":{"ttlSeconds":0}}}`)))).To(Succeed())
		Expect(idler.Spec.Sandbox.TTLSeconds).To(BeZero())
		_ = newAgent(ctx, "prompt", platformv1beta1.SandboxSpec{Enabled: ptr.To(true), TTLSeconds: 600, Hibernation: platformv1beta1.SandboxHibernationSuspend})
		_ = newAgent(ctx, "suspends", platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Hibernation: platformv1beta1.SandboxHibernationSuspend})
		_ = newAgent(ctx, "sessions", platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Scope: platformv1beta1.SandboxScopeSession})
		_ = newAgent(ctx, "plain", platformv1beta1.SandboxSpec{})
		// A sandbox's pod is found through the agent's claims: only those carry the agent's name.
		claim := func(name, agent, sandboxName string, cost efficiency.Cost) {
			GinkgoHelper()
			c, err := sandbox.BuildNamedClaim(t.ns, name, "pool", map[string]string{platformv1beta1.LabelAgent: agent})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Create(ctx, c)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, c) })
			if sandboxName == "" {
				return // not bound yet
			}
			Expect(unstructured.SetNestedField(c.Object, sandboxName, "status", "sandbox", "name")).To(Succeed())
			Expect(k8sClient.Status().Update(ctx, c)).To(Succeed())
			t.sources.costs[t.ns+"/"+sandboxName] = cost
		}
		claim("idler-sandbox", "idler", "pool-x7k2p", totalCost(1))
		claim("idler-next", "idler", "", efficiency.Cost{})
		claim("s1-sandbox", "sessions", "pool-aaaaa", totalCost(1))
		claim("s2-sandbox", "sessions", "pool-bbbbb", totalCost(2))
		Expect(t.EvaluateOnce(ctx)).To(Succeed())

		r := t.report(ctx, "managedagent-idler")
		Expect(r.Labels).To(HaveKeyWithValue(platformv1beta1.LabelTenant, "globex"))
		Expect(r.Status.MonthlyCost.String()).To(Equal("730"))
		Expect(r.Status.Findings).To(HaveLen(1))
		Expect(r.Status.Findings[0].Type).To(Equal(platformv1beta1.FindingIdleSandboxTime))
		Expect(r.Status.Findings[0].Evidence).To(ContainElements(
			HaveField("Value", "97%"), And(HaveField("Name", "ttlSeconds"), HaveField("Value", "1800"))))
		alias, since := litellm.KeyAlias(t.ns, "idler"), t.now.Add(-7*testDay).Unix()
		Expect(store.asked).To(ContainElements(fmt.Sprintf("sum %s %d", alias, since), fmt.Sprintf("buckets %s %d %d 5m0s", alias, since, t.now.Unix())))
		Expect(store.asked).NotTo(ContainElement(ContainSubstring(litellm.KeyAlias(t.ns, "plain"))))
		Expect(store.deadline).To(And(BeNumerically(">", 0), BeNumerically("<=", 10*time.Second)))

		Expect(r.Status.Findings[0].Patch).To(MatchJSON(`{"spec":{"sandbox":{"hibernation":"Suspend","ttlSeconds":900}}}`), "a timeout only replaces its sandbox")

		Expect(t.reason(ctx, "managedagent-prompt")).To(Equal("Evaluated"))
		Expect(t.report(ctx, "managedagent-prompt").Status.Findings).To(BeEmpty())
		Expect(t.report(ctx, "managedagent-plain")).To(BeNil(), "it has no sandbox")
		for _, name := range []string{"managedagent-suspends", "managedagent-sessions"} {
			Expect(t.report(ctx, name).Status.Findings).To(ConsistOf(HaveField("Patch", MatchJSON(`{"spec":{"sandbox":{"ttlSeconds":900}}}`))), "its sandboxes stop at the timeout")
		}
		Expect(t.report(ctx, "managedagent-sessions").Status.MonthlyCost.String()).To(Equal("2200"), "both of its sessions' sandboxes, $2,190")
		Expect(t.report(ctx, "managedagent-suspends").Status.MonthlyCost).To(BeNil(), "no sandbox to price")
	})

	It("leaves a placed agent to the member cluster it runs on", func(ctx SpecContext) {
		_ = newAgent(ctx, "placed", platformv1beta1.SandboxSpec{Enabled: ptr.To(true)}, func(ma *platformv1beta1.ManagedAgent) {
			ma.Spec.Placement = &platformv1beta1.PlacementSpec{}
		})
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.report(ctx, "managedagent-placed")).To(BeNil())
	})

	It("counts from when the rest of the agent has worked, not from its sandbox's last start", func(ctx SpecContext) {
		t.Usage = &fakeEfficiencyUsage{seconds: 30 * 3600, active: 12}
		ma := newAgent(ctx, "mended", platformv1beta1.SandboxSpec{Enabled: ptr.To(true)})
		model := func(status metav1.ConditionStatus, ago time.Duration) string {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), ma)).To(Succeed())
			apimeta.RemoveStatusCondition(&ma.Status.Conditions, platformv1beta1.ConditionModelReady)
			apimeta.SetStatusCondition(&ma.Status.Conditions, metav1.Condition{Type: platformv1beta1.ConditionModelReady, Status: status, Reason: "Reconciled", LastTransitionTime: metav1.NewTime(t.now.Add(-ago))})
			Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())
			Expect(t.EvaluateOnce(ctx)).To(Succeed())
			return t.reason(ctx, "managedagent-mended")
		}
		Expect(model(metav1.ConditionFalse, 30*testDay)).To(Equal(platformv1beta1.ReasonWindowNotElapsed))
		Expect(model(metav1.ConditionTrue, 6*testDay)).To(Equal(platformv1beta1.ReasonWindowNotElapsed))
		Expect(model(metav1.ConditionTrue, 7*testDay)).To(Equal("Evaluated"))
	})

	It("keeps the findings of every agent when the usage store does not answer", func(ctx SpecContext) {
		store := &fakeEfficiencyUsage{seconds: 30 * 3600, active: 12}
		t.Usage = store
		_ = newAgent(ctx, "first", platformv1beta1.SandboxSpec{Enabled: ptr.To(true)})
		_ = newAgent(ctx, "second", platformv1beta1.SandboxSpec{Enabled: ptr.To(true)})
		Expect(t.EvaluateOnce(ctx)).To(Succeed())

		store.err, store.asked = errors.New("connection reset"), nil
		Expect(t.EvaluateOnce(ctx)).To(MatchError(ContainSubstring("asking Postgres: connection reset")))
		Expect(store.asked).To(HaveLen(1), "a store that is away is not asked again for each agent")
		for _, name := range []string{"managedagent-first", "managedagent-second"} {
			Expect(t.reason(ctx, name)).To(Equal(platformv1beta1.ReasonSourceUnavailable))
			Expect(t.report(ctx, name).Status.Findings).To(HaveLen(1))
		}
	})

	It("says that nothing measures an agent when there is no usage store", func(ctx SpecContext) {
		_ = newAgent(ctx, "unmetered", platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Scope: platformv1beta1.SandboxScopeSession, WarmReplicas: 2})
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.reason(ctx, "managedagent-unmetered")).To(Equal(platformv1beta1.ReasonNoUtilizationSource))
		Expect(t.report(ctx, "managedagent-unmetered").Status.Findings).To(BeEmpty())
	})

	It("removes the report of an agent whose sandbox is turned off", func(ctx SpecContext) {
		ma := newAgent(ctx, "was", platformv1beta1.SandboxSpec{Enabled: ptr.To(true)})
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.report(ctx, "managedagent-was")).NotTo(BeNil())
		ma.Spec.Sandbox.Enabled = ptr.To(false)
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.report(ctx, "managedagent-was")).To(BeNil())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), ma)).To(Succeed())
		Expect(ma.Annotations).NotTo(HaveKey(platformv1beta1.AnnotationEfficiency), "the agent itself is not changed")
	})

	It("leaves out an agent that is being deleted, and one that opted out", func(ctx SpecContext) {
		store := &fakeEfficiencyUsage{}
		t.Usage = store
		going := newAgent(ctx, "going", platformv1beta1.SandboxSpec{Enabled: ptr.To(true)})
		going.Finalizers = []string{"test.agentidp.io/hold"}
		Expect(k8sClient.Update(ctx, going)).To(Succeed())
		Expect(k8sClient.Delete(ctx, going)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(going), going)).To(Succeed())
			going.Finalizers = nil
			Expect(k8sClient.Update(ctx, going)).To(Succeed())
		})
		out := newAgent(ctx, "out", platformv1beta1.SandboxSpec{Enabled: ptr.To(true)})
		out.Annotations = map[string]string{platformv1beta1.AnnotationEfficiency: "ignore"}
		Expect(k8sClient.Update(ctx, out)).To(Succeed())
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.report(ctx, "managedagent-going")).To(BeNil())
		Expect(t.report(ctx, "managedagent-out")).To(BeNil())
		Expect(store.asked).NotTo(ContainElement(ContainSubstring(t.ns)))
	})

	It("sizes an agent's sandboxes by the most any of them used, gone or not", func(ctx SpecContext) {
		t.Usage = &fakeEfficiencyUsage{active: 1}
		sb := platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Scope: platformv1beta1.SandboxScopeSession, WarmReplicas: 1,
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}
		_ = newAgent(ctx, "sized", sb)
		_ = newAgent(ctx, "sized-too", sb)
		_ = newAgent(ctx, "unseen", sb)
		// One sandbox of its own that ended, one adopted from its warm pool, and others' that used more.
		for name, cores := range map[string]float64{
			platformv1beta1.AgentSessionName("sized", "c1") + "-sandbox": 0.1, "sized-sandbox-pool-x7k2p": 0.25, "sized-sandbox-pool-x7k2p-more": 8,
			platformv1beta1.AgentSessionName("sized-too", "c1") + "-sandbox": 0.8, "sized-other": 8, "xsized-sandbox": 8,
		} {
			t.sources.set(signalCPUP95, t.ns+"/"+name, cores)
		}
		t.sources.set(signalCPUP95, "elsewhere/sized-sandbox", 8)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.report(ctx, "managedagent-sized").Status.Findings).To(BeEmpty())
		Expect(t.reason(ctx, "managedagent-sized")).To(Equal(platformv1beta1.ReasonWindowNotElapsed), "its use was first seen just now")

		t.now = t.now.Add(7 * testDay)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.report(ctx, "managedagent-sized").Status.Findings).To(ConsistOf(And(HaveField("Type", platformv1beta1.FindingOversizedRequests),
			HaveField("Patch", MatchJSON(`{"spec":{"sandbox":{"resources":{"requests":{"cpu":"300m"}}}}}`)))))
		Expect(t.report(ctx, "managedagent-sized-too").Status.Findings).To(BeEmpty())
		Expect(t.reason(ctx, "managedagent-unseen")).To(Equal(platformv1beta1.ReasonNoUtilizationSource))
	})

	It("sizes a warm pool by the claims on it", func(ctx SpecContext) {
		t.Usage = &fakeEfficiencyUsage{active: 1}
		sb := platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Scope: platformv1beta1.SandboxScopeSession, WarmReplicas: 4}
		_ = newAgent(ctx, "large", sb)
		_ = newAgent(ctx, "short", sb)
		t.sources.set(signalClaimPeak, t.ns+"/large-sandbox-pool", 1)
		t.sources.set(signalClaimPeak, t.ns+"/short-sandbox-pool", 6)
		t.sources.set(signalColdShare, t.ns+"/short-sandbox-pool", 0.5)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.report(ctx, "managedagent-large").Status.Findings).To(ConsistOf(HaveField("Type", platformv1beta1.FindingOversizedWarmPool)))
		Expect(t.report(ctx, "managedagent-short").Status.Findings).To(ConsistOf(HaveField("Type", platformv1beta1.FindingUndersizedWarmPool)))
	})

	It("calls a warm pool idle only without a session, live or metered", func(ctx SpecContext) {
		store := &fakeEfficiencyUsage{}
		t.Usage = store
		_ = newAgent(ctx, "warm", platformv1beta1.SandboxSpec{Enabled: ptr.To(true), Scope: platformv1beta1.SandboxScopeSession, WarmReplicas: 2})
		session := func(name, agent string, ended bool) {
			as := &platformv1beta1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: t.ns}, Spec: platformv1beta1.AgentSessionSpec{AgentRef: agent}}
			Expect(k8sClient.Create(ctx, as)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, as) })
			if ended {
				as.Status.EndedAt = ptr.To(metav1.NewTime(t.now.Add(-8 * testDay)))
				Expect(k8sClient.Status().Update(ctx, as)).To(Succeed())
			}
		}
		findings := func() []platformv1beta1.EfficiencyFinding {
			GinkgoHelper()
			Expect(t.EvaluateOnce(ctx)).To(Succeed())
			return t.report(ctx, "managedagent-warm").Status.Findings
		}
		session("over", "warm", true)
		session("other", "cold", false)
		Expect(findings()).To(ConsistOf(HaveField("Type", platformv1beta1.FindingIdleWarmPool)))
		store.active = 1
		Expect(findings()).To(BeEmpty())
		store.active = 0
		session("live", "warm", false)
		Expect(findings()).To(BeEmpty())
	})
})
