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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

var _ = Describe("EfficiencyEvaluator on the fleet", func() {
	It("finds a member idle once no agent has been placed on it for the sizing window", func(ctx SpecContext) {
		t := newCollectorSpec(ctx)
		member := func(name string) string {
			GinkgoHelper()
			fc := &platformv1beta1.FleetCluster{ObjectMeta: metav1.ObjectMeta{Name: name + "-" + randSuffix()},
				Spec: platformv1beta1.FleetClusterSpec{Backend: platformv1beta1.FleetClusterBackend{OCM: &platformv1beta1.FleetClusterOCM{ManagedCluster: name}}}}
			Expect(k8sClient.Create(ctx, fc)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, fc) })
			return fc.Name
		}
		idle, busy := member("idle"), member("busy")
		place := func(ctx context.Context, clusters ...string) {
			GinkgoHelper()
			ma := &platformv1beta1.ManagedAgent{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: t.ns, Name: "placed"}, ma)).To(Succeed())
			ma.Status.Placement = &platformv1beta1.PlacementStatus{}
			for _, c := range clusters {
				ma.Status.Placement.Clusters = append(ma.Status.Placement.Clusters, platformv1beta1.ClusterPlacementStatus{Cluster: c})
			}
			Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())
		}
		ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Name: "placed", Namespace: t.ns}, Spec: platformv1beta1.ManagedAgentSpec{
			Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
			Model:   platformv1beta1.ModelSpec{Backend: platformv1beta1.ModelBackendExternalAPI, Provider: "openai", Model: "m"}}}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, ma) })
		place(ctx, busy)

		findings := func(cluster string) []platformv1beta1.EfficiencyFinding {
			GinkgoHelper()
			r := &platformv1beta1.EfficiencyReport{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testDefaultNamespace, Name: "fleetcluster-" + cluster}, r)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, r) })
			Expect(r.Spec.TargetRef).To(Equal(platformv1beta1.EfficiencyTargetRef{Kind: "FleetCluster", Name: cluster}))
			return r.Status.Findings
		}
		start := t.now
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(findings(idle)).To(BeEmpty(), "it has only just been looked at")

		t.now = start.Add(7*testDay - time.Second)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(findings(idle)).To(BeEmpty())
		t.now = start.Add(7 * testDay)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(findings(idle)).To(HaveLen(1))
		Expect(findings(idle)[0].Type).To(Equal(platformv1beta1.FindingIdleCluster))
		Expect(findings(idle)[0].FirstObserved.Time).To(BeTemporally("==", start), "idle since it was first seen empty")
		Expect(findings(busy)).To(BeEmpty())

		By("an agent moves to the idle cluster: the other one is empty from now on")
		place(ctx, idle)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(findings(idle)).To(BeEmpty())
		Expect(findings(busy)).To(BeEmpty())
		t.now = t.now.Add(7 * testDay)
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		Expect(findings(idle)).To(BeEmpty())
		Expect(findings(busy)).To(HaveLen(1))
	})

	It("does not judge a member that is being removed", func(ctx SpecContext) {
		t := newCollectorSpec(ctx)
		fc := &platformv1beta1.FleetCluster{ObjectMeta: metav1.ObjectMeta{Name: "going-" + randSuffix(), Finalizers: []string{"test.agentidp.io/hold"}},
			Spec: platformv1beta1.FleetClusterSpec{Backend: platformv1beta1.FleetClusterBackend{OCM: &platformv1beta1.FleetClusterOCM{ManagedCluster: "going"}}}}
		Expect(k8sClient.Create(ctx, fc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, fc)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(fc), fc)).To(Succeed())
			fc.Finalizers = nil
			Expect(k8sClient.Update(ctx, fc)).To(Succeed())
		})
		Expect(t.EvaluateOnce(ctx)).To(Succeed())
		r := &platformv1beta1.EfficiencyReport{}
		err := k8sClient.Get(ctx, client.ObjectKey{Namespace: testDefaultNamespace, Name: "fleetcluster-" + fc.Name}, r)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})
})
