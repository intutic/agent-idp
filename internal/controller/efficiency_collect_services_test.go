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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/sandboxserver"
)

var _ = Describe("EfficiencyEvaluator on sandbox services", func() {
	const (
		gi    = 1 << 30
		one   = "0e9b1c2d-0000-4000-8000-000000000001"
		two   = "0e9b1c2d-0000-4000-8000-000000000002"
		three = "0e9b1c2d-0000-4000-8000-000000000003"
	)
	var t *collectorSpec
	BeforeEach(func(ctx SpecContext) { t = newCollectorSpec(ctx) })

	// newService requests 4 CPUs and 4 GiB for each sandbox.
	newService := func(ctx context.Context, name, class string, flavor platformv1beta1.SandboxServiceFlavor) *platformv1beta1.SandboxService {
		GinkgoHelper()
		ss := &platformv1beta1.SandboxService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: t.ns},
			Spec: platformv1beta1.SandboxServiceSpec{Flavor: flavor, Callers: []string{t.ns}, ClassName: class, TenantRef: "globex",
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("4Gi")}}}}
		if flavor == platformv1beta1.SandboxServiceFlavorNative {
			ss.Spec.Native = &platformv1beta1.SandboxServiceNative{}
			ss.Spec.Auth = &platformv1beta1.SandboxServiceAuth{ServiceAccounts: []platformv1beta1.SandboxServiceAccount{{Namespace: t.ns, Name: "caller"}}}
		} else {
			ss.Spec.TrueForge.TenantName = "acme"
		}
		Expect(k8sClient.Create(ctx, ss)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, ss) })
		ss.Status.Conditions = t.ready()
		Expect(k8sClient.Status().Update(ctx, ss)).To(Succeed())
		return ss
	}
	// used records a sandbox pod that used cpu cores and that many GiB, for a dollar an hour.
	used := func(pod string, cpu float64) {
		key := t.ns + "/" + pod
		t.sources.set(signalCPUP95, key, cpu)
		t.sources.set(signalMemPeak, key, cpu*gi)
		t.sources.costs[key] = totalCost(1)
	}
	// judged is the report on a service that has been measured for the whole sizing window.
	judged := func(ctx context.Context, name string) *platformv1beta1.EfficiencyReport {
		GinkgoHelper()
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		t.now = t.now.Add(7 * testDay)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		return t.report(ctx, "sandboxservice-"+name)
	}
	of := func(name string) map[string]string { return map[string]string{sandboxserver.LabelSandboxService: name} }

	It("sizes a service on its busiest sandbox, running or finished", func(ctx SpecContext) {
		_ = newService(ctx, "own", "", platformv1beta1.SandboxServiceFlavorTrueForge)
		_ = t.pod(ctx, "sbx-"+one, of("own"))
		_ = t.pod(ctx, "sbx-"+two, of("own"))
		used("sbx-"+one, 0.5)
		used("sbx-"+two, 1)
		used("nsbx-"+three, 9)
		used("web-0", 9)
		t.sources.set(signalCPUP95, "elsewhere/sbx-"+three, 9)
		t.sources.set(signalMemPeak, "elsewhere/sbx-"+three, 9*gi)

		r := judged(ctx, "own")
		Expect(r.Labels).To(HaveKeyWithValue(platformv1beta1.LabelTenant, "globex"))
		Expect(r.Status.MonthlyCost.String()).To(Equal("1500"))
		Expect(r.Status.Findings).To(HaveLen(1))
		Expect(r.Status.Findings[0].Type).To(Equal(platformv1beta1.FindingOversizedRequests))
		Expect(r.Status.Findings[0].Patch).To(Equal(`{"spec":{"resources":{"requests":{"cpu":"1200m","memory":"1280Mi"}}}}`))

		By("a sandbox that ran in the window and is gone")
		used("sbx-"+three, 3.5)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		r = t.report(ctx, "sandboxservice-own")
		Expect(r.Status.Findings).To(BeEmpty())
		Expect(r.Status.MonthlyCost.String()).To(Equal("2200"))
	})

	It("waits until it has seen usage for the whole sizing window", func(ctx SpecContext) {
		_ = newService(ctx, "fresh", "", platformv1beta1.SandboxServiceFlavorNative)
		_ = t.pod(ctx, "nsbx-"+one, of("fresh"))
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.reason(ctx, "sandboxservice-fresh")).To(Equal(platformv1beta1.ReasonNoUtilizationSource))

		// The service has been ready for 30 days, but Prometheus starts here.
		used("nsbx-"+one, 0.5)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.reason(ctx, "sandboxservice-fresh")).To(Equal(platformv1beta1.ReasonWindowNotElapsed))
		t.now = t.now.Add(6 * testDay)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.reason(ctx, "sandboxservice-fresh")).To(Equal(platformv1beta1.ReasonWindowNotElapsed))
		t.now = t.now.Add(testDay)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.report(ctx, "sandboxservice-fresh").Status.Findings).To(HaveLen(1))
	})

	It("does not judge a service whose finished sandboxes may be another's", func(ctx SpecContext) {
		_ = newService(ctx, "left", "", platformv1beta1.SandboxServiceFlavorTrueForge)
		_ = newService(ctx, "right", "", platformv1beta1.SandboxServiceFlavorTrueForge)
		_ = t.pod(ctx, "sbx-"+one, of("left"))
		_ = t.pod(ctx, "sbx-"+two, of("right"))
		used("sbx-"+one, 0.5)
		used("sbx-"+two, 3.5)
		Expect(judged(ctx, "left").Status.Findings).To(HaveLen(1), "every sandbox still says whose it is")
		Expect(t.report(ctx, "sandboxservice-right").Status.Findings).To(BeEmpty())

		used("sbx-"+three, 3.5)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.reason(ctx, "sandboxservice-left")).To(Equal(platformv1beta1.ReasonNoUtilizationSource))
		Expect(t.report(ctx, "sandboxservice-left").Status.Findings).To(BeEmpty())
	})

	It("does not size sandboxes an external provider runs", func(ctx SpecContext) {
		class := &platformv1beta1.SandboxClass{ObjectMeta: metav1.ObjectMeta{Name: "effr-" + randSuffix()},
			Spec: platformv1beta1.SandboxClassSpec{Provider: platformv1beta1.SandboxProviderExternal, External: &platformv1beta1.SandboxClassExternal{
				ControllerName: "x.example.com", TemplateRef: platformv1beta1.SandboxTemplateRef{APIGroup: "x.example.com", Kind: "TestTemplate", Name: "t"}}}}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, class) })
		_ = newService(ctx, "vm", class.Name, platformv1beta1.SandboxServiceFlavorNative)
		_ = t.pod(ctx, "launcher-1", of("vm"))
		used("launcher-1", 0.5)
		used("nsbx-"+one, 0.5)
		Expect(judged(ctx, "vm").Status.Findings).To(BeEmpty())
		Expect(t.reason(ctx, "sandboxservice-vm")).To(Equal(platformv1beta1.ReasonNoUtilizationSource))
	})

	It("reports on no service that opted out", func(ctx SpecContext) {
		ss := newService(ctx, "out", "", platformv1beta1.SandboxServiceFlavorTrueForge)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.report(ctx, "sandboxservice-out")).NotTo(BeNil())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ss), ss)).To(Succeed())
		ss.Annotations = map[string]string{platformv1beta1.AnnotationEfficiency: "ignore"}
		Expect(k8sClient.Update(ctx, ss)).To(Succeed())
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(t.report(ctx, "sandboxservice-out")).To(BeNil())
	})
})
