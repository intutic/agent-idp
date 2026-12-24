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
	"maps"
	"slices"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/efficiency"
	"github.com/intutic/agent-idp/pkg/litellm"
)

// fakeEfficiencySources is a Prometheus and a cost source that answer from memory.
type fakeEfficiencySources struct {
	util     map[string]map[string]float64 // signal -> "namespace/pod" -> value
	costs    map[string]efficiency.Cost
	idleGPU  efficiency.Sample
	utilErr  error
	costErr  error
	prices   map[string]litellm.ModelPrice
	priceErr error
	asked    map[string]time.Duration // signal -> window
	calls    int
	deadline time.Duration // the longest any call was given
}

func (f *fakeEfficiencySources) note(ctx context.Context, name string, window time.Duration) {
	f.calls++
	if f.asked == nil {
		f.asked = map[string]time.Duration{}
	}
	f.asked[name] = window
	left := time.Duration(1<<63 - 1)
	if d, ok := ctx.Deadline(); ok {
		left = time.Until(d)
	}
	f.deadline = max(f.deadline, left)
}

func (f *fakeEfficiencySources) answer(ctx context.Context, signal string, window time.Duration) (map[string]float64, error) {
	f.note(ctx, signal, window)
	if f.utilErr != nil {
		return nil, f.utilErr
	}
	return maps.Clone(f.util[signal]), nil
}

func (f *fakeEfficiencySources) Requests(ctx context.Context, w time.Duration) (map[string]float64, error) {
	return f.answer(ctx, signalRequests, w)
}
func (f *fakeEfficiencySources) PeakConcurrent(ctx context.Context, w time.Duration) (map[string]float64, error) {
	return f.answer(ctx, signalPeakConcurrent, w)
}
func (f *fakeEfficiencySources) WaitingFraction(ctx context.Context, w time.Duration) (map[string]float64, error) {
	return f.answer(ctx, signalWaitingFraction, w)
}
func (f *fakeEfficiencySources) GPUUtil(ctx context.Context, w time.Duration) (map[string]float64, error) {
	return f.answer(ctx, signalGPUUtil, w)
}
func (f *fakeEfficiencySources) GPUMemPeakFraction(ctx context.Context, w time.Duration) (map[string]float64, error) {
	return f.answer(ctx, signalGPUMemPeak, w)
}
func (f *fakeEfficiencySources) CPUP95(ctx context.Context, w time.Duration) (map[string]float64, error) {
	return f.answer(ctx, signalCPUP95, w)
}
func (f *fakeEfficiencySources) MemPeak(ctx context.Context, w time.Duration) (map[string]float64, error) {
	return f.answer(ctx, signalMemPeak, w)
}
func (f *fakeEfficiencySources) Seen(ctx context.Context, w time.Duration) (map[string]float64, error) {
	return f.answer(ctx, signalSeen, w)
}
func (f *fakeEfficiencySources) PromptTokens(ctx context.Context, w time.Duration) (map[string]float64, error) {
	return f.answer(ctx, signalPromptTokens, w)
}
func (f *fakeEfficiencySources) OutputTokens(ctx context.Context, w time.Duration) (map[string]float64, error) {
	return f.answer(ctx, signalOutputTokens, w)
}
func (f *fakeEfficiencySources) ClaimPeak(ctx context.Context, w time.Duration) (map[string]float64, error) {
	return f.answer(ctx, signalClaimPeak, w)
}
func (f *fakeEfficiencySources) ColdShare(ctx context.Context, w time.Duration) (map[string]float64, error) {
	return f.answer(ctx, signalColdShare, w)
}
func (f *fakeEfficiencySources) ModelPrices(ctx context.Context) (map[string]litellm.ModelPrice, error) {
	f.note(ctx, "ModelPrices", 0)
	return maps.Clone(f.prices), f.priceErr
}
func (f *fakeEfficiencySources) PodCosts(ctx context.Context, w time.Duration) (map[string]efficiency.Cost, error) {
	f.note(ctx, "PodCosts", w)
	return maps.Clone(f.costs), f.costErr
}
func (f *fakeEfficiencySources) IdleGPUCost(ctx context.Context, w time.Duration) (efficiency.Sample, error) {
	f.note(ctx, "IdleGPUCost", w)
	return f.idleGPU, f.costErr
}

const (
	testDay = 24 * time.Hour
	// testWeekSeen is what Prometheus answers for a pod it has scraped for longer than was asked.
	testWeekSeen = float64((7*testDay + 2*time.Minute) / time.Second)
)

// totalCost is an hourly cost with no parts.
func totalCost(usd float64) efficiency.Cost { return efficiency.Cost{Total: efficiency.Known(usd)} }

var _ = Describe("EfficiencyEvaluator", func() {
	var (
		sources  *fakeEfficiencySources
		recorder *record.FakeRecorder
		e        *EfficiencyEvaluator
		ns       string
		now      time.Time
		writes   int // requests the evaluator made to change something
	)

	BeforeEach(func(ctx SpecContext) {
		base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		writes = 0
		// The API server ignores an update that changes nothing, so the resourceVersion cannot show one.
		counting := interceptor.NewClient(base, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
				writes++
				return c.Create(ctx, o, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
				writes++
				return c.Update(ctx, o, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, o client.Object, opts ...client.SubResourceUpdateOption) error {
				writes++
				return c.SubResource(sub).Update(ctx, o, opts...)
			},
		})
		// Half past the hour, in a zone that is not UTC.
		now = time.Now().In(time.FixedZone("IST", 19800)).Truncate(time.Hour).Add(30 * time.Minute)
		sources = &fakeEfficiencySources{util: map[string]map[string]float64{}, costs: map[string]efficiency.Cost{}}
		recorder = record.NewFakeRecorder(20)
		e = &EfficiencyEvaluator{
			Client: counting, Reader: k8sClient, Recorder: recorder, Namespace: testDefaultNamespace,
			Settings:    EfficiencySettings{Enabled: true, Interval: time.Minute, IdleWindow: testDay, SizingWindow: 7 * testDay, CostProvider: "opencost"},
			Utilization: sources, Costs: sources, Now: func() time.Time { return now },
		}
		ns = "effr-" + randSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns,
			Labels: map[string]string{platformv1beta1.LabelTenant: "acme"}}})).To(Succeed())
	})

	// newPool is a Standalone pool that has served for ready, with one ready replica that Prometheus
	// has scraped for the whole window.
	newPool := func(ctx context.Context, name string, ready time.Duration) (*platformv1beta1.ModelPool, string) {
		pool := &platformv1beta1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: platformv1beta1.ModelPoolSpec{BaseModel: "qwen-0.5b", ArtifactRef: "a",
				Autoscaling: platformv1beta1.ModelPoolAutoscaling{MinReplicas: 1, MaxReplicas: 1, TargetQueueDepth: 4},
				Serving:     platformv1beta1.ModelPoolServing{Mode: servingModeStandalone}},
		}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, pool) })
		pool.Status.Conditions = []metav1.Condition{{Type: platformv1beta1.ConditionServing, Status: metav1.ConditionTrue,
			Reason: "DeploymentReady", LastTransitionTime: metav1.NewTime(now.Add(-ready))}}
		Expect(k8sClient.Status().Update(ctx, pool)).To(Succeed())
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-standalone-7d9f-x2x4z", Namespace: ns, Labels: map[string]string{platformv1beta1.LabelModelPool: name}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "vllm", Image: "vllm"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)) })
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		key := ns + "/" + pod.Name
		sources.set(signalSeen, key, testWeekSeen)
		return pool, key
	}
	get := func(ctx context.Context, name string) *platformv1beta1.EfficiencyReport {
		GinkgoHelper()
		r := &platformv1beta1.EfficiencyReport{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, r)).To(Succeed())
		return r
	}
	evaluated := func(r *platformv1beta1.EfficiencyReport) *metav1.Condition {
		return apimeta.FindStatusCondition(r.Status.Conditions, platformv1beta1.ConditionEvaluated)
	}

	It("lets an idle Standalone pool scale to zero where the cluster can wake it, by itself when asked", func(ctx SpecContext) {
		pool, pod := newPool(ctx, "sleepy", 8*testDay)
		sources.set(signalRequests, pod, 0)
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		Expect(get(ctx, "modelpool-sleepy").Status.Findings).To(ConsistOf(HaveField("Patch", "")))

		pool.Annotations = map[string]string{platformv1beta1.AnnotationEfficiency: platformv1beta1.EfficiencyApply}
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		e.StandaloneToZero, e.Settings.Apply = true, true
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pool), pool)).To(Succeed())
		Expect(pool.Spec.Autoscaling.MinReplicas).To(BeZero())
		Expect(pool.Annotations[platformv1beta1.AnnotationEfficiencyApplied]).To(ContainSubstring(`"undo":{"spec":{"autoscaling":{"minReplicas":1}`))
	})

	It("prices a pool's tokens, and compares them with the model its owner names", func(ctx SpecContext) {
		e.Prices = sources
		pool, pod := newPool(ctx, "priced", 8*testDay)
		plain, plainPod := newPool(ctx, "unnamed", 8*testDay)
		_ = plain
		for _, key := range []string{pod, plainPod} {
			sources.set(signalRequests, key, 900)
			sources.set(signalPromptTokens, key, 24e6)
			sources.set(signalOutputTokens, key, 24e6)
			sources.costs[key] = totalCost(1)
		}
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		Expect(sources.asked).NotTo(HaveKey("ModelPrices"), "no pool names a model")
		Expect(get(ctx, "modelpool-priced").Status.CostPerMillionTokens.String()).To(Equal("500m"))

		pool.Annotations = map[string]string{platformv1beta1.AnnotationCompareModel: "gpt-small"}
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		sources.prices = map[string]litellm.ModelPrice{"gpt-small": {InputPerToken: 1e-07, OutputPerToken: 4e-07}}
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		Expect(sources.asked).To(HaveKey("ModelPrices"))
		Expect(sources.deadline).To(BeNumerically("<=", 10*time.Second))
		Expect(get(ctx, "modelpool-priced").Status.Findings).To(ConsistOf(And(
			HaveField("Type", platformv1beta1.FindingCostlierThanExternal), HaveField("MonthlySavings.String()", "370"))))
		Expect(get(ctx, "modelpool-unnamed").Status.Findings).To(BeEmpty())

		sources.priceErr = errors.New("connection refused")
		Expect(e.EvaluateOnce(ctx)).To(MatchError(ContainSubstring("asking LiteLLM: connection refused")))
		Expect(evaluated(get(ctx, "modelpool-priced")).Reason).To(Equal(platformv1beta1.ReasonSourceUnavailable))
		Expect(get(ctx, "modelpool-priced").Status.Findings).To(HaveLen(1), "kept while the source is away")
	})

	It("offers a barely used GPU's pool the sharing the cluster has, as a patch the API takes", func(ctx SpecContext) {
		inv := &platformv1beta1.PlatformInventory{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
		Expect(k8sClient.Create(ctx, inv)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, inv) })
		inv.Status.Accelerators = []platformv1beta1.InventoryAccelerator{
			{Class: "gpu-l4", Mechanism: platformv1beta1.AcceleratorDevicePlugin, Sharing: "timeslice", Nodes: 1, Allocatable: 4}}
		Expect(k8sClient.Status().Update(ctx, inv)).To(Succeed())

		pool, pod := newPool(ctx, "roomy", 30*testDay)
		pool.Spec.Hardware = &platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1}
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		sources.set(signalRequests, pod, 9)
		sources.set(signalGPUMemPeak, pod, 0.3)
		Expect(e.EvaluateOnce(ctx)).To(Succeed())

		r := get(ctx, "modelpool-roomy")
		Expect(r.Status.Findings).To(HaveLen(1))
		Expect(r.Status.Findings[0].Type).To(Equal(platformv1beta1.FindingOversizedAccelerator))
		Expect(k8sClient.Patch(ctx, pool, client.RawPatch(types.MergePatchType, []byte(r.Status.Findings[0].Patch)))).To(Succeed())
		Expect(pool.Spec.Hardware.Fractional).To(Equal("timeslice"))
		Expect(pool.Spec.Hardware.GPUFraction).To(Equal("0.5"))
	})

	It("reports an idle pool once, and writes nothing while nothing changes", func(ctx SpecContext) {
		pool, pod := newPool(ctx, "idle", 30*testDay)
		sources.set(signalRequests, pod, 0)
		sources.costs[pod] = totalCost(1)
		Expect(e.EvaluateOnce(ctx)).To(Succeed())

		r := get(ctx, "modelpool-idle")
		Expect(r.Spec).To(Equal(platformv1beta1.EfficiencyReportSpec{TargetRef: platformv1beta1.EfficiencyTargetRef{Kind: "ModelPool", Namespace: ns, Name: "idle"}}))
		Expect(r.OwnerReferences).To(HaveLen(1))
		Expect(r.OwnerReferences[0].UID).To(Equal(pool.UID))
		Expect(r.Labels).To(Equal(map[string]string{platformv1beta1.LabelOwnerKind: "ModelPool", platformv1beta1.LabelOwnerName: "idle",
			platformv1beta1.LabelTenant: "acme"}))
		Expect(r.Status.Findings).To(HaveLen(1))
		Expect(r.Status.Findings[0].Type).To(Equal(platformv1beta1.FindingIdlePool))
		Expect(r.Status.Findings[0].FirstObserved.Unix()).To(Equal(now.Unix()))
		Expect(r.Status.CostSource).To(Equal(platformv1beta1.CostSourceOpenCost))
		Expect(r.Status.MonthlyCost.String()).To(Equal("730"))
		Expect(r.Status.MonthlySavings).To(BeNil(), "a Standalone pool cannot scale to zero")
		Expect(evaluated(r).Status).To(Equal(metav1.ConditionTrue))
		findings, cycles := efficiencyMetrics()
		Expect(findings).To(Equal(map[string]float64{"IdlePool": 1}))
		Expect(cycles).To(BeNumerically(">", 0))

		By("asking each source once, and never for longer than ten seconds")
		Expect(sources.calls).To(Equal(14))
		Expect(sources.deadline).To(And(BeNumerically(">", 0), BeNumerically("<=", 10*time.Second)))
		Expect(sources.asked).To(Equal(map[string]time.Duration{signalRequests: testDay, signalGPUUtil: testDay, "PodCosts": testDay, "IdleGPUCost": testDay,
			signalPeakConcurrent: 7 * testDay, signalWaitingFraction: 7 * testDay, signalGPUMemPeak: 7 * testDay, signalCPUP95: 7 * testDay,
			signalMemPeak: 7 * testDay, signalSeen: 7*testDay + 2*time.Minute,
			signalPromptTokens: testDay, signalOutputTokens: testDay, signalClaimPeak: 7 * testDay, signalColdShare: 7 * testDay}))

		By("a second cycle whose cost differs by less than the rounding")
		now = now.Add(time.Minute)
		sources.costs[pod] = totalCost(1.001)
		writes = 0
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		Expect(writes).To(BeZero())
		Expect(get(ctx, "modelpool-idle").ResourceVersion).To(Equal(r.ResourceVersion))
		Expect(recorder.Events).To(HaveLen(1))
		Expect(<-recorder.Events).To(Equal("Normal EfficiencyFinding " + r.Status.Findings[0].Summary))

		By("a cost that did change, which keeps when the finding was first seen")
		sources.costs[pod] = totalCost(2)
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		changed := get(ctx, "modelpool-idle")
		Expect(changed.Status.MonthlyCost.String()).To(Equal("1500"))
		Expect(changed.Status.Findings[0].FirstObserved).To(Equal(r.Status.Findings[0].FirstObserved))
		Expect(recorder.Events).To(BeEmpty())

		By("traffic")
		sources.set(signalRequests, pod, 12)
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		Expect(get(ctx, "modelpool-idle").Status.Findings).To(BeEmpty())
		findings, _ = efficiencyMetrics()
		Expect(findings).To(BeEmpty())
	})

	It("keeps the last findings when a source does not answer", func(ctx SpecContext) {
		_, pod := newPool(ctx, "kept", 30*testDay)
		sources.set(signalRequests, pod, 0)
		sources.costs[pod] = totalCost(1)
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		before := get(ctx, "modelpool-kept")

		_, _ = newPool(ctx, "fresh", 30*testDay)
		sources.utilErr = errors.New("connection refused")
		Expect(e.EvaluateOnce(ctx)).To(MatchError(ContainSubstring("connection refused")))
		after := get(ctx, "modelpool-kept")
		Expect(after.Status.Findings).To(Equal(before.Status.Findings))
		Expect(after.Status.MonthlyCost).To(Equal(before.Status.MonthlyCost))
		for _, name := range []string{"modelpool-kept", "modelpool-fresh"} {
			c := evaluated(get(ctx, name))
			Expect(c.Status).To(Equal(metav1.ConditionFalse))
			Expect(c.Reason).To(Equal(platformv1beta1.ReasonSourceUnavailable))
			Expect(c.Message).To(ContainSubstring("Prometheus"))
		}

		By("still failing, with another error: nothing is written")
		sources.utilErr = errors.New("read tcp 10.0.0.1:50123: i/o timeout")
		writes = 0
		Expect(e.EvaluateOnce(ctx)).NotTo(Succeed())
		Expect(writes).To(BeZero())
		Expect(get(ctx, "modelpool-kept").ResourceVersion).To(Equal(after.ResourceVersion))

		By("the cost source failing instead")
		sources.utilErr, sources.costErr = nil, errors.New("502")
		sources.set(signalRequests, pod, 5)
		Expect(e.EvaluateOnce(ctx)).NotTo(Succeed())
		after = get(ctx, "modelpool-kept")
		Expect(after.Status.Findings).To(Equal(before.Status.Findings))
		Expect(evaluated(after).Message).To(ContainSubstring("OpenCost"))

		By("both answering again")
		sources.costErr = nil
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		after = get(ctx, "modelpool-kept")
		Expect(after.Status.Findings).To(BeEmpty())
		Expect(evaluated(after).Status).To(Equal(metav1.ConditionTrue))
	})

	It("says why a pool was not judged, without a source that is not configured", func(ctx SpecContext) {
		_, _ = newPool(ctx, "unmeasured", 30*testDay)
		_, _ = newPool(ctx, "new", time.Hour)
		e.Utilization, e.Costs, e.Settings.CostProvider = nil, nil, ""
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		for name, reason := range map[string]string{"unmeasured": platformv1beta1.ReasonNoTrafficSignal, "new": platformv1beta1.ReasonWindowNotElapsed} {
			r := get(ctx, "modelpool-"+name)
			Expect(evaluated(r).Status).To(Equal(metav1.ConditionFalse))
			Expect(evaluated(r).Reason).To(Equal(reason))
			Expect(evaluated(r).Message).NotTo(BeEmpty())
			Expect(r.Status.CostSource).To(Equal(platformv1beta1.CostSourceNone))
			Expect(r.Status.MonthlyCost).To(BeNil())
		}
	})

	It("deletes the report of a pool that opts out, and restores one that was edited", func(ctx SpecContext) {
		pool, pod := newPool(ctx, "opt", 30*testDay)
		sources.set(signalRequests, pod, 0)
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		r := get(ctx, "modelpool-opt")
		want := r.DeepCopy()

		r.Labels = map[string]string{"mine": "kept"}
		r.OwnerReferences = nil
		Expect(k8sClient.Update(ctx, r)).To(Succeed())
		r.Status.Findings[0].Summary = "Delete everything."
		Expect(k8sClient.Status().Update(ctx, r)).To(Succeed())
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		r = get(ctx, "modelpool-opt")
		Expect(r.OwnerReferences).To(Equal(want.OwnerReferences))
		Expect(r.Status.Findings).To(Equal(want.Status.Findings))
		Expect(r.Labels).To(And(HaveKeyWithValue("mine", "kept"), HaveKeyWithValue(platformv1beta1.LabelOwnerName, "opt")))

		pool.Annotations = map[string]string{platformv1beta1.AnnotationEfficiency: "ignore"}
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		for range 2 {
			Expect(e.EvaluateOnce(ctx)).To(Succeed())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(r), r))).To(BeTrue())
		}
	})

	It("leaves a member cluster's report alone", func(ctx SpecContext) {
		pool, pod := newPool(ctx, "shared", 30*testDay)
		sources.set(signalRequests, pod, 0)
		member := &platformv1beta1.EfficiencyReport{ObjectMeta: metav1.ObjectMeta{Name: "modelpool-shared", Namespace: ns},
			Spec: platformv1beta1.EfficiencyReportSpec{Cluster: "east", TargetRef: platformv1beta1.EfficiencyTargetRef{Kind: "ModelPool", Name: "shared"}}}
		Expect(k8sClient.Create(ctx, member)).To(Succeed())
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		pool.Annotations = map[string]string{platformv1beta1.AnnotationEfficiency: "ignore"}
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		Expect(get(ctx, "modelpool-shared").ResourceVersion).To(Equal(member.ResourceVersion))
	})

	It("survives a pool that is gone, and hands the reports to the mirror", func(ctx SpecContext) {
		gone, _ := newPool(ctx, "gone", 30*testDay)
		_, pod := newPool(ctx, "stays", 30*testDay)
		sources.set(signalRequests, pod, 0)
		agent := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: ns},
			Spec: platformv1beta1.ManagedAgentSpec{Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model: platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "m"}}}
		Expect(k8sClient.Create(ctx, agent)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, agent) })
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		Expect(k8sClient.Delete(ctx, gone)).To(Succeed())

		var mirrored []platformv1beta1.EfficiencyReport
		e.Mirror = func(_ context.Context, reports []platformv1beta1.EfficiencyReport) error {
			mirrored = slices.DeleteFunc(reports, func(r platformv1beta1.EfficiencyReport) bool { return r.Namespace != ns })
			return errors.New("the hub is away")
		}
		Expect(e.EvaluateOnce(ctx)).To(Succeed())
		Expect(mirrored).To(HaveLen(1))
		Expect(mirrored[0].Name).To(Equal("modelpool-stays"))
		Expect(mirrored[0].Status.Findings).To(HaveLen(1))
	})

	It("keeps a candidate's age while it holds, in the operator's namespace for a cluster-scoped target", func(ctx SpecContext) {
		fc := &platformv1beta1.FleetCluster{ObjectMeta: metav1.ObjectMeta{Name: "effr-" + randSuffix()},
			Spec: platformv1beta1.FleetClusterSpec{Backend: platformv1beta1.FleetClusterBackend{OCM: &platformv1beta1.FleetClusterOCM{ManagedCluster: "east"}}}}
		Expect(k8sClient.Create(ctx, fc)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, fc) })
		key := client.ObjectKey{Namespace: testDefaultNamespace, Name: "fleetcluster-" + fc.Name}
		cycle := func(held bool) (time.Time, []platformv1beta1.EfficiencyCandidate) {
			GinkgoHelper()
			s, _, err := e.snapshot(ctx)
			Expect(err).NotTo(HaveOccurred())
			var since time.Time
			if held {
				since = s.heldSince(fc, string(platformv1beta1.FindingIdleCluster), "east")
			}
			_, err = e.write(ctx, s, &targetResult{owner: fc}, nil)
			Expect(err).NotTo(HaveOccurred())
			r := &platformv1beta1.EfficiencyReport{}
			Expect(k8sClient.Get(ctx, key, r)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, r) })
			Expect(r.Spec.TargetRef).To(Equal(platformv1beta1.EfficiencyTargetRef{Kind: "FleetCluster", Name: fc.Name}))
			return since, r.Status.Candidates
		}
		first := now
		since, candidates := cycle(true)
		Expect(since.Unix()).To(Equal(first.Unix()))
		Expect(candidates).To(HaveLen(1))
		now = now.Add(time.Hour)
		since, candidates = cycle(true)
		Expect(since.Unix()).To(Equal(first.Unix()))
		Expect(candidates).To(HaveLen(1))
		_, candidates = cycle(false)
		Expect(candidates).To(BeEmpty())
		since, _ = cycle(true)
		Expect(since.Unix()).To(Equal(now.Unix()))
	})

	It("keeps the eight findings that save the most", func(ctx SpecContext) {
		pool, _ := newPool(ctx, "many", 30*testDay)
		s, _, err := e.snapshot(ctx)
		Expect(err).NotTo(HaveOccurred())
		found := make([]platformv1beta1.EfficiencyFinding, 0, 9)
		for i := range 9 {
			f := platformv1beta1.EfficiencyFinding{Type: platformv1beta1.FindingIdleAcceleratorCapacity, Summary: fmt.Sprint(i),
				Confidence: platformv1beta1.ConfidenceHigh, Window: metav1.Duration{Duration: testDay}}
			if i != 4 {
				f.MonthlySavings = resource.NewQuantity(int64(10*(i+1)), resource.DecimalSI)
			}
			found = append(found, f)
		}
		r, err := e.write(ctx, s, &targetResult{owner: pool, findings: found}, nil)
		Expect(err).NotTo(HaveOccurred())
		order := make([]string, 0, 8)
		for _, f := range r.Status.Findings {
			order = append(order, f.Summary)
		}
		Expect(order).To(Equal([]string{"8", "7", "6", "5", "3", "2", "1", "0"}))
		Expect(r.Status.MonthlySavings.String()).To(Equal("400"))
		Expect(recorder.Events).To(HaveLen(1), "one Event for a new type, however many findings it has")
	})

	It("runs on the leader only, until it is stopped", func(ctx SpecContext) {
		var runnable manager.LeaderElectionRunnable = e
		Expect(runnable.NeedLeaderElection()).To(BeTrue())
		_, _ = newPool(ctx, "started", time.Hour)
		run, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- e.Start(run) }()
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "modelpool-started"}, &platformv1beta1.EfficiencyReport{})
		}, "10s", "50ms").Should(Succeed())
		stop()
		Eventually(done, "5s").Should(Receive(BeNil()))
	})
})

// efficiencyMetrics is the open findings by type and the number of cycles, as the operator exports them.
func efficiencyMetrics() (findings map[string]float64, cycles uint64) {
	GinkgoHelper()
	families, err := metrics.Registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	findings = map[string]float64{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			switch f.GetName() {
			case "agentidp_efficiency_findings":
				findings[m.GetLabel()[0].GetValue()] = m.GetGauge().GetValue()
			case "agentidp_efficiency_cycle_seconds":
				cycles = m.GetHistogram().GetSampleCount()
			}
		}
	}
	return findings, cycles
}

func (f *fakeEfficiencySources) set(signal, pod string, v float64) {
	if f.util[signal] == nil {
		f.util[signal] = map[string]float64{}
	}
	f.util[signal][pod] = v
}

func TestObservePool(t *testing.T) {
	now := time.Now()
	const replica = "p-standalone-7d9f-aaaaa"
	pod := func(name string, age time.Duration, ready bool, labels map[string]string) corev1.Pod {
		p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, CreationTimestamp: metav1.NewTime(now.Add(-age)),
			Labels: map[string]string{platformv1beta1.LabelModelPool: "p"}}}
		maps.Copy(p.Labels, labels)
		if ready {
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		}
		return p
	}
	standalone := func() *platformv1beta1.ModelPool {
		return &platformv1beta1.ModelPool{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "p"},
			Spec: platformv1beta1.ModelPoolSpec{Serving: platformv1beta1.ModelPoolServing{Mode: servingModeStandalone},
				Autoscaling: platformv1beta1.ModelPoolAutoscaling{MinReplicas: 2, MaxReplicas: 3, TargetQueueDepth: 4}},
			Status: platformv1beta1.ModelPoolStatus{Conditions: []metav1.Condition{{Type: platformv1beta1.ConditionServing, Status: metav1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(now.Add(-20 * testDay))}}}}
	}
	rayService := func() *platformv1beta1.ModelPool {
		p := standalone()
		p.Spec.Serving.Mode = "RayService"
		return p
	}
	gpu := func(p *platformv1beta1.ModelPool, hw platformv1beta1.HardwareSpec) *platformv1beta1.ModelPool {
		p.Spec.Hardware = &hw
		return p
	}
	// offers is an inventory of classes, each with how it is shared.
	offers := func(classAndSharing ...string) (out []platformv1beta1.InventoryAccelerator) {
		for i := 0; i < len(classAndSharing); i += 2 {
			out = append(out, platformv1beta1.InventoryAccelerator{Class: classAndSharing[i], Sharing: classAndSharing[i+1]})
		}
		return out
	}
	base := efficiency.PoolObservation{ReadyFor: 20 * testDay, Replicas: 1, MinReplicas: 2, MaxReplicas: 3, TargetQueueDepth: 4}
	with := func(change func(*efficiency.PoolObservation)) efficiency.PoolObservation {
		o := base
		change(&o)
		return o
	}
	for name, tc := range map[string]struct {
		pool  *platformv1beta1.ModelPool
		pods  []corev1.Pod
		util  map[string]map[string]float64
		costs map[string]efficiency.Cost
		want  efficiency.PoolObservation
		cost  efficiency.Cost

		accelerators []platformv1beta1.InventoryAccelerator
	}{
		"no pods": {pool: standalone(), want: with(func(o *efficiency.PoolObservation) { o.Replicas = 0 })},
		"not serving": {pool: func() *platformv1beta1.ModelPool {
			p := standalone()
			p.Status.Conditions[0].Status = metav1.ConditionFalse
			return p
		}(),
			want: with(func(o *efficiency.PoolObservation) { o.ReadyFor, o.Replicas = 0, 0 })},
		"the pool's figures are its replicas' together": {pool: standalone(),
			pods: []corev1.Pod{pod(replica, testDay, true, nil), pod("p-standalone-7d9f-bbbbb", testDay, true, nil),
				{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "other", Labels: map[string]string{platformv1beta1.LabelModelPool: "q"}}},
				{ObjectMeta: metav1.ObjectMeta{Namespace: "elsewhere", Name: replica, Labels: map[string]string{platformv1beta1.LabelModelPool: "p"}}}},
			util: map[string]map[string]float64{
				signalRequests:        {"ns/" + replica: 1, "ns/p-standalone-7d9f-bbbbb": 2, "ns/other": 100, "elsewhere/" + replica: 100},
				signalPeakConcurrent:  {"ns/" + replica: 3, "ns/p-standalone-7d9f-bbbbb": 4},
				signalWaitingFraction: {"ns/" + replica: 0.1, "ns/p-standalone-7d9f-bbbbb": 0.3},
				signalGPUUtil:         {"ns/" + replica: 0.25, "ns/p-standalone-7d9f-bbbbb": 0.75},
				signalGPUMemPeak:      {"ns/" + replica: 0.5, "ns/p-standalone-7d9f-bbbbb": 0.25},
				signalSeen:            {"ns/" + replica: testWeekSeen, "ns/p-standalone-7d9f-bbbbb": 60}},
			costs: map[string]efficiency.Cost{
				"ns/" + replica: {CPU: efficiency.Known(1), RAM: efficiency.Known(2), GPU: efficiency.Known(3), Total: efficiency.Known(6)}, "ns/p-standalone-7d9f-bbbbb": totalCost(1), "ns/other": totalCost(50)},
			want: with(func(o *efficiency.PoolObservation) {
				o.Replicas, o.ReadyFor = 2, 7*testDay+2*time.Minute
				o.Requests, o.PeakConcurrent, o.WaitingFraction = efficiency.Known(3), efficiency.Known(7), efficiency.Known(0.3)
				o.GPUUtil, o.GPUMemPeak = efficiency.Known(0.5), efficiency.Known(0.5)
				o.Cost = efficiency.Cost{CPU: efficiency.Known(1), RAM: efficiency.Known(2), GPU: efficiency.Known(3), Total: efficiency.Known(7)}
			}),
			cost: efficiency.Cost{CPU: efficiency.Known(1), RAM: efficiency.Known(2), GPU: efficiency.Known(3), Total: efficiency.Known(7)}},
		"Prometheus let in ten minutes ago": {pool: standalone(), pods: []corev1.Pod{pod(replica, 20*testDay, true, nil)},
			util: map[string]map[string]float64{signalRequests: {"ns/" + replica: 0}, signalSeen: {"ns/" + replica: 600}},
			want: with(func(o *efficiency.PoolObservation) { o.ReadyFor, o.Requests = 10*time.Minute, efficiency.Known(0) })},
		"a ready replica nothing was measured for": {pool: standalone(),
			pods: []corev1.Pod{pod(replica, testDay, true, nil), pod("p-standalone-7d9f-bbbbb", testDay, true, nil)},
			util: map[string]map[string]float64{signalRequests: {"ns/" + replica: 0}, signalSeen: {"ns/" + replica: testWeekSeen}},
			want: with(func(o *efficiency.PoolObservation) { o.Replicas, o.ReadyFor = 2, 7*testDay+2*time.Minute })},
		"replicas that are gone, or starting, did serve": {pool: standalone(),
			pods: []corev1.Pod{pod(replica, testDay, true, nil), pod("p-standalone-7d9f-bbbbb", time.Minute, false, nil),
				func() corev1.Pod {
					p := pod("p-standalone-7d9f-ddddd", testDay, true, nil)
					p.Status.Phase = corev1.PodFailed
					return p
				}()},
			util: map[string]map[string]float64{
				signalRequests: {"ns/" + replica: 0, "ns/p-standalone-7d9f-bbbbb": 1, "ns/p-standalone-5c5c-ccccc": 2, "ns/p-standalone-7d9f-ddddd": 4, "ns/p-standalone-prefill-7d9f-eeeee": 8, "ns/xp-standalone-7d9f-aaaaa": 16},
				signalSeen: {"ns/" + replica: testWeekSeen, "ns/p-standalone-7d9f-bbbbb": 60, "ns/p-standalone-5c5c-ccccc": testWeekSeen, "ns/p-standalone-7d9f-ddddd": 60,
					"ns/p-standalone-prefill-7d9f-eeeee": 60, "ns/xp-standalone-7d9f-aaaaa": 60}},
			want: with(func(o *efficiency.PoolObservation) {
				o.ReadyFor, o.Requests = 7*testDay+2*time.Minute, efficiency.Known(7)
			})},
		"a RayService: its head serves nothing and stays, its youngest pod limits the history": {pool: rayService(),
			pods:  []corev1.Pod{pod("p-raycluster-head", 9*testDay, true, map[string]string{"ray.io/node-type": "head"}), pod("p-raycluster-worker-1", 3*testDay, true, nil)},
			util:  map[string]map[string]float64{signalRequests: {"ns/p-raycluster-worker-1": 0}, signalSeen: {"ns/p-raycluster-worker-1": testWeekSeen}},
			costs: map[string]efficiency.Cost{"ns/p-raycluster-head": totalCost(0.5), "ns/p-raycluster-worker-1": totalCost(2)},
			want: with(func(o *efficiency.PoolObservation) {
				o.CanScaleToZero, o.ReadyFor, o.Requests, o.Cost = true, 3*testDay, efficiency.Known(0), totalCost(2)
			}),
			cost: totalCost(2.5)},
		"whole GPUs": {pool: gpu(standalone(), platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 2, Fractional: "none"}),
			pods: []corev1.Pod{pod(replica, testDay, true, nil), pod("p-standalone-7d9f-bbbbb", testDay, true, nil)},
			want: with(func(o *efficiency.PoolObservation) { o.Replicas, o.GPUs = 2, 4 })},
		"a shared GPU, count unset": {pool: gpu(standalone(), platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Fractional: "mps"}),
			pods: []corev1.Pod{pod(replica, testDay, true, nil)},
			want: with(func(o *efficiency.PoolObservation) { o.GPUs, o.GPUShared = 1, true })},
		"a whole GPU of a class the cluster also shares": {pool: gpu(standalone(), platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1}),
			accelerators: offers("gpu-a100", "timeslice", "gpu-l4", "mig", "gpu-l4", "mps", "gpu-l4", "none"),
			pods:         []corev1.Pod{pod(replica, testDay, true, nil)},
			want:         with(func(o *efficiency.PoolObservation) { o.GPUs, o.Sharing = 1, "mps" })},
		"a class the cluster shares by MIG only, or not at all": {pool: gpu(standalone(), platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 1}),
			accelerators: offers("gpu-a100", "timeslice", "gpu-l4", "mig", "gpu-l4", "none"),
			pods:         []corev1.Pod{pod(replica, testDay, true, nil)},
			want:         with(func(o *efficiency.PoolObservation) { o.GPUs = 1 })},
		"two GPUs, of which there is no share": {pool: gpu(standalone(), platformv1beta1.HardwareSpec{Accelerator: "gpu-l4", Count: 2}),
			accelerators: offers("gpu-l4", "timeslice"),
			pods:         []corev1.Pod{pod(replica, testDay, true, nil)},
			want:         with(func(o *efficiency.PoolObservation) { o.GPUs = 2 })},
		"KAI's shares, for a Standalone pool": {pool: gpu(standalone(), platformv1beta1.HardwareSpec{Accelerator: "gpu-l4"}),
			accelerators: offers("gpu-l4", "kai"),
			pods:         []corev1.Pod{pod(replica, testDay, true, nil)},
			want:         with(func(o *efficiency.PoolObservation) { o.GPUs, o.Sharing = 1, "kai" })},
		"KAI's shares, which a RayService cannot use": {pool: gpu(rayService(), platformv1beta1.HardwareSpec{Accelerator: "gpu-l4"}),
			accelerators: offers("gpu-l4", "kai", "gpu-l4", "timeslice"),
			pods:         []corev1.Pod{pod("p-raycluster-worker-1", 20*testDay, true, nil)},
			want: with(func(o *efficiency.PoolObservation) {
				o.CanScaleToZero, o.GPUs, o.Sharing = true, 1, "timeslice"
			})},
		"hardware with no accelerator": {pool: gpu(standalone(), platformv1beta1.HardwareSpec{Accelerator: "none", Count: 1}),
			pods: []corev1.Pod{pod(replica, testDay, true, nil)}, want: base},
	} {
		s := &evalSnapshot{now: now, pods: tc.pods, util: tc.util, costs: tc.costs, accelerators: tc.accelerators}
		got, cost := s.observePool(tc.pool)
		// The API keeps whole seconds; so do the ages here.
		got.ReadyFor = got.ReadyFor.Round(time.Second)
		if got != tc.want {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, tc.want)
		}
		if cost != tc.cost {
			t.Errorf("%s: cost %+v, want %+v", name, cost, tc.cost)
		}
	}
}
