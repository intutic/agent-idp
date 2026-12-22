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
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/efficiency"
)

var _ = Describe("EfficiencyEvaluator on the cluster itself", func() {
	var (
		t   *collectorSpec
		inv *platformv1beta1.PlatformInventory
	)
	BeforeEach(func(ctx SpecContext) {
		t = newCollectorSpec(ctx)
		t.Namespace = t.ns
		inv = &platformv1beta1.PlatformInventory{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
		Expect(k8sClient.Create(ctx, inv)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, inv) })
	})

	gpus := func(class, sharing string, allocatable, requested int64) platformv1beta1.InventoryAccelerator {
		return platformv1beta1.InventoryAccelerator{Class: class, Mechanism: platformv1beta1.AcceleratorDevicePlugin, Sharing: sharing, Nodes: 1, Allocatable: allocatable, Requested: requested}
	}
	has := func(ctx context.Context, accelerators ...platformv1beta1.InventoryAccelerator) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(inv), inv)).To(Succeed())
		inv.Status.Accelerators = accelerators
		Expect(k8sClient.Status().Update(ctx, inv)).To(Succeed())
	}
	// after judges the cluster once d has passed.
	after := func(ctx context.Context, d time.Duration) *platformv1beta1.EfficiencyReport {
		GinkgoHelper()
		t.now = t.now.Add(d)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		r := t.report(ctx, "platforminventory-cluster")
		Expect(r).NotTo(BeNil())
		return r
	}
	evidence := func(name, value string) types.GomegaMatcher {
		return HaveField("Evidence", ContainElement(platformv1beta1.EfficiencyEvidence{Name: name, Value: value}))
	}

	It("names accelerators that nothing has asked for since the idle window began", func(ctx SpecContext) {
		t.sources.idleGPU = efficiency.Known(3)
		has(ctx, gpus("gpu-l4", "none", 2, 1), gpus("gpu-h100", "none", 8, 8))
		began := t.now
		r := after(ctx, 0)
		Expect(r.OwnerReferences).To(ConsistOf(HaveField("UID", inv.UID)))
		Expect(r.Spec.TargetRef).To(Equal(platformv1beta1.EfficiencyTargetRef{Kind: "PlatformInventory", Name: "cluster"}))
		Expect(r.Status.Findings).To(BeEmpty())
		Expect(after(ctx, testDay-time.Minute).Status.Findings).To(BeEmpty())

		By("a new operator, which knows only what the report says")
		fresh := *t.EfficiencyEvaluator
		t.EfficiencyEvaluator = &fresh
		found := after(ctx, time.Minute).Status.Findings
		Expect(found).To(HaveLen(1))
		Expect(found[0]).To(And(HaveField("Type", platformv1beta1.FindingIdleAcceleratorCapacity), HaveField("Patch", ""),
			evidence("class", "gpu-l4"), evidence("allocatable", "2"), evidence("requested", "1"), evidence("idleFor", "24h")))
		Expect(found[0].FirstObserved.Unix()).To(Equal(began.Unix()))
		Expect(found[0].MonthlySavings.String()).To(Equal("2200"))

		By("the GPU asked for, and idle again: the clock restarts")
		has(ctx, gpus("gpu-l4", "none", 2, 2))
		r = after(ctx, time.Minute)
		Expect(r.Status.Findings).To(BeEmpty())
		Expect(r.Status.Candidates).To(BeEmpty())
		has(ctx, gpus("gpu-l4", "none", 2, 1))
		Expect(after(ctx, time.Minute).Status.Findings).To(BeEmpty())
		Expect(after(ctx, testDay).Status.Findings).To(HaveLen(1))

		By("the node gone")
		has(ctx)
		r = after(ctx, time.Minute)
		Expect(r.Status.Findings).To(BeEmpty())
		Expect(r.Status.Candidates).To(BeEmpty())
	})

	It("splits the cost between idle classes, and dates each by its own beginning", func(ctx SpecContext) {
		t.sources.idleGPU = efficiency.Known(4)
		has(ctx, gpus("gpu-l4", "none", 1, 0))
		began := t.now
		_ = after(ctx, 0)
		has(ctx, gpus("gpu-l4", "none", 1, 0), gpus("gpu-a100", "none", 4, 1))
		_ = after(ctx, time.Hour)
		found := after(ctx, testDay).Status.Findings
		Expect(found).To(HaveLen(2), "the largest saving first")
		Expect(found[0]).To(evidence("class", "gpu-a100"))
		Expect(found[0].MonthlySavings.String()).To(Equal("2200"))
		Expect(found[0].FirstObserved.Unix()).To(Equal(began.Add(time.Hour).Unix()))
		Expect(found[1]).To(evidence("class", "gpu-l4"))
		Expect(found[1].MonthlySavings.String()).To(Equal("730"))
		Expect(found[1].FirstObserved.Unix()).To(Equal(began.Unix()))
	})

	It("does not call a shared GPU idle while any share of it is taken", func(ctx SpecContext) {
		has(ctx, gpus("gpu-l4", "timeslice", 10, 1), gpus("gpu-a100", "mig", 7, 0))
		_ = after(ctx, 0)
		found := after(ctx, testDay).Status.Findings
		Expect(found).To(ConsistOf(evidence("class", "gpu-a100")))
		Expect(found[0].MonthlySavings).To(BeNil(), "no cost source reports what idle GPUs cost")
	})

	It("names a RuntimeClass that sandboxes use and that accounts for no overhead", func(ctx SpecContext) {
		runtimeClass := func(name string, overhead *nodev1.Overhead) string {
			rc := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: name + "-" + randSuffix()}, Handler: "runsc", Overhead: overhead}
			Expect(k8sClient.Create(ctx, rc)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, rc) })
			return rc.Name
		}
		sandboxClass := func(runtimeClass string) {
			sc := &platformv1beta1.SandboxClass{ObjectMeta: metav1.ObjectMeta{Name: "effr-" + randSuffix()}, Spec: platformv1beta1.SandboxClassSpec{
				Provider: platformv1beta1.SandboxProviderAgentSandbox, AgentSandbox: &platformv1beta1.SandboxClassAgentSandbox{RuntimeClassName: runtimeClass}}}
			Expect(k8sClient.Create(ctx, sc)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, sc) })
		}
		bare, unused := runtimeClass("bare", nil), runtimeClass("unused", nil)
		counted := runtimeClass("counted", &nodev1.Overhead{PodFixed: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")}})
		absent := "absent-" + randSuffix()
		for _, name := range []string{bare, bare, counted, absent} {
			sandboxClass(name)
		}
		of := func(name string) types.GomegaMatcher { return ContainElement(evidence("runtimeClass", name)) }
		Expect(after(ctx, 0).Status.Findings).NotTo(of(bare))
		Expect(after(ctx, testDay-time.Minute).Status.Findings).NotTo(of(bare))
		found := after(ctx, time.Minute).Status.Findings
		Expect(found).To(And(of(bare), Not(of(unused)), Not(of(counted)), Not(of(absent))))
		Expect(slices.DeleteFunc(found, func(f platformv1beta1.EfficiencyFinding) bool { return f.Evidence[0].Value != bare })).
			To(ConsistOf(HaveField("Type", platformv1beta1.FindingMissingRuntimeOverhead)), "once, however many classes name it")
	})
})
