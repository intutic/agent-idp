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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/metering"
)

// fakeUsageStore is a UsageStore test double keyed by AgentSession name — real Postgres
// behavior (ON CONFLICT dedup, the authority-table source filtering) is covered by
// pkg/metering/store_test.go against a real Postgres; this fake only needs to stand in for
// "the store returned these numbers for this session" at the reconciler-wiring level.
type fakeUsageStore struct {
	bySession map[string]metering.AgentUsage
	err       error
}

func (f *fakeUsageStore) SumBySession(_ context.Context, session string) (metering.AgentUsage, error) {
	if f.err != nil {
		return metering.AgentUsage{}, f.err
	}
	return f.bySession[session], nil
}

var _ = Describe("AgentSessionReconciler", func() {
	It("rolls up UsageStore sums onto status.usage, keyed by the session object's own Name", func() {
		session := &platformv1alpha1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "sess-rollup", Namespace: testDefaultNamespace},
			Spec:       platformv1alpha1.AgentSessionSpec{AgentRef: "my-agent"},
		}
		Expect(k8sClient.Create(ctx, session)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, session) })

		store := &fakeUsageStore{bySession: map[string]metering.AgentUsage{
			"sess-rollup": {TokensIn: 128, TokensOut: 64, USDCost: 0.0042, SandboxSeconds: 30},
		}}
		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), UsageStore: store}

		result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: session.Name, Namespace: testDefaultNamespace}})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(sessionMeteringRequeueInterval))

		var got platformv1alpha1.AgentSession
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: session.Name, Namespace: testDefaultNamespace}, &got)).To(Succeed())
		Expect(got.Status.Usage.TokensIn).To(Equal(int64(128)))
		Expect(got.Status.Usage.TokensOut).To(Equal(int64(64)))
		Expect(got.Status.Usage.SandboxSeconds).To(Equal(int64(30)))
		Expect(got.Status.Usage.USDCost).NotTo(BeNil())
		Expect(got.Status.Usage.USDCost.AsApproximateFloat64()).To(BeNumerically("~", 0.004, 0.001))
	})

	It("degrades to a requeue-only no-op when UsageStore is nil", func() {
		session := &platformv1alpha1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "sess-nil-store", Namespace: testDefaultNamespace},
			Spec:       platformv1alpha1.AgentSessionSpec{AgentRef: "my-agent"},
		}
		Expect(k8sClient.Create(ctx, session)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, session) })

		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: session.Name, Namespace: testDefaultNamespace}})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(sessionMeteringRequeueInterval))

		var got platformv1alpha1.AgentSession
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: session.Name, Namespace: testDefaultNamespace}, &got)).To(Succeed())
		Expect(got.Status.Usage.LastEventTime).To(BeNil())
	})

	It("stops heartbeating once status.endedAt is set", func() {
		session := &platformv1alpha1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "sess-ended", Namespace: testDefaultNamespace},
			Spec:       platformv1alpha1.AgentSessionSpec{AgentRef: "my-agent"},
		}
		Expect(k8sClient.Create(ctx, session)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, session) })
		now := metav1.Now()
		session.Status.EndedAt = &now
		Expect(k8sClient.Status().Update(ctx, session)).To(Succeed())

		store := &fakeUsageStore{bySession: map[string]metering.AgentUsage{
			"sess-ended": {TokensIn: 999},
		}}
		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), UsageStore: store}
		result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: session.Name, Namespace: testDefaultNamespace}})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())

		var got platformv1alpha1.AgentSession
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: session.Name, Namespace: testDefaultNamespace}, &got)).To(Succeed())
		Expect(got.Status.Usage.TokensIn).To(Equal(int64(0)), "ended session must not be re-rolled-up")
	})

	It("gives two sessions on the same agent distinct totals, not the whole agent's sum", func() {
		sessionA := &platformv1alpha1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "sess-distinct-a", Namespace: testDefaultNamespace},
			Spec:       platformv1alpha1.AgentSessionSpec{AgentRef: "shared-agent"},
		}
		sessionB := &platformv1alpha1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "sess-distinct-b", Namespace: testDefaultNamespace},
			Spec:       platformv1alpha1.AgentSessionSpec{AgentRef: "shared-agent"},
		}
		Expect(k8sClient.Create(ctx, sessionA)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, sessionA) })
		Expect(k8sClient.Create(ctx, sessionB)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, sessionB) })

		store := &fakeUsageStore{bySession: map[string]metering.AgentUsage{
			"sess-distinct-a": {TokensIn: 10},
			"sess-distinct-b": {TokensIn: 20},
		}}
		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), UsageStore: store}

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: sessionA.Name, Namespace: testDefaultNamespace}})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: sessionB.Name, Namespace: testDefaultNamespace}})
		Expect(err).NotTo(HaveOccurred())

		var gotA, gotB platformv1alpha1.AgentSession
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sessionA.Name, Namespace: testDefaultNamespace}, &gotA)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sessionB.Name, Namespace: testDefaultNamespace}, &gotB)).To(Succeed())
		Expect(gotA.Status.Usage.TokensIn).To(Equal(int64(10)))
		Expect(gotB.Status.Usage.TokensIn).To(Equal(int64(20)), "must not equal session A's total or the whole agent's sum")
	})
})
