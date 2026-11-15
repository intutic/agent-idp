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
	"time"

	"k8s.io/utils/ptr"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/kagent/instance"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/sessionrouter"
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
		session := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "sess-rollup", Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: "my-agent"},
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

		var got platformv1beta1.AgentSession
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: session.Name, Namespace: testDefaultNamespace}, &got)).To(Succeed())
		Expect(got.Status.Usage.TokensIn).To(Equal(int64(128)))
		Expect(got.Status.Usage.TokensOut).To(Equal(int64(64)))
		Expect(got.Status.Usage.SandboxSeconds).To(Equal(int64(30)))
		Expect(got.Status.Usage.USDCost).NotTo(BeNil())
		Expect(got.Status.Usage.USDCost.AsApproximateFloat64()).To(BeNumerically("~", 0.004, 0.001))
	})

	It("degrades to a requeue-only no-op when UsageStore is nil", func() {
		session := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "sess-nil-store", Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: "my-agent"},
		}
		Expect(k8sClient.Create(ctx, session)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, session) })

		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: session.Name, Namespace: testDefaultNamespace}})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(sessionMeteringRequeueInterval))

		var got platformv1beta1.AgentSession
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: session.Name, Namespace: testDefaultNamespace}, &got)).To(Succeed())
		Expect(got.Status.Usage.LastEventTime).To(BeNil())
	})

	It("stops heartbeating once status.endedAt is set", func() {
		session := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "sess-ended", Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: "my-agent"},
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

		var got platformv1beta1.AgentSession
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: session.Name, Namespace: testDefaultNamespace}, &got)).To(Succeed())
		Expect(got.Status.Usage.TokensIn).To(Equal(int64(0)), "ended session must not be re-rolled-up")
	})

	It("gives two sessions on the same agent distinct totals, not the whole agent's sum", func() {
		sessionA := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "sess-distinct-a", Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: "shared-agent"},
		}
		sessionB := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "sess-distinct-b", Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: "shared-agent"},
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

		var gotA, gotB platformv1beta1.AgentSession
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sessionA.Name, Namespace: testDefaultNamespace}, &gotA)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sessionB.Name, Namespace: testDefaultNamespace}, &gotB)).To(Succeed())
		Expect(gotA.Status.Usage.TokensIn).To(Equal(int64(10)))
		Expect(gotB.Status.Usage.TokensIn).To(Equal(int64(20)), "must not equal session A's total or the whole agent's sum")
	})
})

var _ = Describe("AgentSessionReconciler per-session sandbox claims (M5b)", func() {
	sessionScopedAgent := func(name string, warmPool string) *platformv1beta1.ManagedAgent {
		ma := newSandboxTestAgent(name)
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{
			Enabled: ptr.To(true), Scope: platformv1beta1.SandboxScopeSession, WarmPool: warmPool, TTLSeconds: 600,
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		return ma
	}
	newSession := func(name string, ma *platformv1beta1.ManagedAgent) *platformv1beta1.AgentSession {
		s := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: ma.Name, ContextID: "ctx-" + name},
		}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, s) })
		return s
	}
	getClaim := func(s *platformv1beta1.AgentSession) (*unstructured.Unstructured, error) {
		claim := &unstructured.Unstructured{}
		claim.SetGroupVersionKind(sandbox.SandboxClaimGVK)
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: sandbox.SessionClaimName(s)}, claim)
		return claim, err
	}

	It("claims one sandbox per session from the agent's pool, tracks TTL and endpoint, and releases on session end", func() {
		ma := sessionScopedAgent("sess-scoped-"+randSuffix(), "")
		s := newSession("sess-a-"+randSuffix(), ma)
		store := &fakeUsageStore{bySession: map[string]metering.AgentUsage{}}
		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), UsageStore: store,
			Applier: NewApplier(k8sClient, k8sClient.Scheme())}
		key := types.NamespacedName{Name: s.Name, Namespace: testDefaultNamespace}
		reconcile := func() (*platformv1beta1.AgentSession, ctrl.Result) {
			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			got := &platformv1beta1.AgentSession{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			return got, res
		}

		By("the claim exists, against the per-agent pool, owned by the session, not ready yet")
		got, res := reconcile()
		Expect(res.RequeueAfter).To(Equal(sessionClaimRequeueInterval), "poll fast while the claim is not ready")
		claim, err := getClaim(s)
		Expect(err).NotTo(HaveOccurred())
		pool, _, _ := unstructured.NestedString(claim.Object, "spec", "warmPoolRef", "name")
		Expect(pool).To(Equal(sandbox.WarmPoolName(ma)))
		Expect(claim.GetLabels()).To(HaveKeyWithValue(platformv1beta1.LabelAgent, ma.Name))
		Expect(claim.GetLabels()).To(HaveKeyWithValue(platformv1beta1.LabelSession, s.Name))
		Expect(claim.GetOwnerReferences()).To(HaveLen(1))
		Expect(claim.GetOwnerReferences()[0].Name).To(Equal(s.Name))
		shutdown, found, err := sandbox.ClaimShutdownTime(claim)
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(shutdown).To(BeTemporally("~", s.CreationTimestamp.Add(600*time.Second), 5*time.Second))
		Expect(got.Status.SandboxClaimRef).To(Equal(sandbox.SessionClaimName(s)))
		Expect(got.Status.StartedAt).NotTo(BeNil())
		cond := findCondition(got.Status.Conditions, platformv1beta1.ConditionSandboxReady)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("SandboxClaimNotReady"))

		By("agent-sandbox adopts a sandbox: endpoint and sandboxID land on the session")
		simulateSandboxAdoption(claim, "sess-a.default.svc.cluster.local")
		Expect(k8sClient.Status().Update(ctx, claim)).To(Succeed())
		got, res = reconcile()
		Expect(res.RequeueAfter).To(Equal(sessionMeteringRequeueInterval))
		Expect(got.Status.Endpoint).To(Equal("http://sess-a.default.svc.cluster.local:8080"))
		Expect(got.Status.SandboxID).To(HavePrefix(sandbox.SessionClaimName(s)))
		Expect(findCondition(got.Status.Conditions, platformv1beta1.ConditionSandboxReady).Reason).To(Equal("SandboxClaimReady"))

		By("metered activity moves the deadline forward; stale activity does not")
		later := metav1.NewTime(time.Now().Add(2 * time.Minute))
		store.bySession[s.Name] = metering.AgentUsage{TokensIn: 1, LastEventTime: later.Time}
		reconcile() // rolls usage.lastEventTime onto status
		reconcile() // refreshes the claim's TTL from it
		claim, err = getClaim(s)
		Expect(err).NotTo(HaveOccurred())
		shutdown2, _, _ := sandbox.ClaimShutdownTime(claim)
		Expect(shutdown2).To(BeTemporally("~", later.Add(600*time.Second), 5*time.Second))
		store.bySession[s.Name] = metering.AgentUsage{TokensIn: 2, LastEventTime: later.Add(-time.Minute)}
		reconcile()
		reconcile()
		claim, _ = getClaim(s)
		shutdown3, _, _ := sandbox.ClaimShutdownTime(claim)
		Expect(shutdown3).To(Equal(shutdown2), "a deadline never moves backwards")

		By("ending the session releases the claim and clears the endpoint, keeping the history")
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		now := metav1.Now()
		got.Status.EndedAt = &now
		Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())
		got, res = reconcile()
		Expect(res.RequeueAfter).To(BeZero())
		_, err = getClaim(s)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the claim must be deleted")
		Expect(got.Status.Endpoint).To(BeEmpty())
		Expect(got.Status.SandboxClaimRef).To(Equal(sandbox.SessionClaimName(s)))
		cond = findCondition(got.Status.Conditions, platformv1beta1.ConditionSandboxReady)
		Expect(cond.Reason).To(Equal("SandboxReleased"))
		Expect(cond.Message).To(ContainSubstring("session ended"))
	})

	It("recreates a session's claim when its pool's template changes, as an agent's own claim is", func() {
		ma := sessionScopedAgent("sess-roll-"+randSuffix(), "")
		s := newSession("sess-roll-"+randSuffix(), ma)
		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), UsageStore: &fakeUsageStore{},
			Applier: NewApplier(k8sClient, k8sClient.Scheme())}
		key := types.NamespacedName{Name: s.Name, Namespace: testDefaultNamespace}

		// Stand in for the sandbox reconciler: the per-agent pool and a template stamped with
		// the hash it was applied from.
		template := &unstructured.Unstructured{}
		template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		template.SetNamespace(testDefaultNamespace)
		template.SetName(sandbox.TemplateName(ma))
		template.SetAnnotations(map[string]string{platformv1beta1.AnnotationSandboxTemplateHash: "hash-1"})
		Expect(unstructured.SetNestedSlice(template.Object, []any{map[string]any{"name": "harness", "image": testHarnessEchoImage}},
			"spec", "podTemplate", "spec", "containers")).To(Succeed())
		Expect(k8sClient.Create(ctx, template)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, template) })
		pool, err := sandbox.BuildWarmPool(ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pool) })

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		claim, err := getClaim(s)
		Expect(err).NotTo(HaveOccurred())
		Expect(claim.GetAnnotations()).To(HaveKeyWithValue(platformv1beta1.AnnotationSandboxTemplateHash, "hash-1"))

		By("the template changes (a new image, command or env): the claim goes, then comes back from it")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(template), template)).To(Succeed())
		template.SetAnnotations(map[string]string{platformv1beta1.AnnotationSandboxTemplateHash: "hash-2"})
		Expect(k8sClient.Update(ctx, template)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		got := &platformv1beta1.AgentSession{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(conditionReason(got.Status.Conditions, platformv1beta1.ConditionSandboxReady)).To(Equal(reasonSandboxRecreating))
		Eventually(func() bool {
			_, err := getClaim(s)
			return apierrors.IsNotFound(err)
		}).Should(BeTrue(), "the claim made from hash-1 is deleted")

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		claim, err = getClaim(s)
		Expect(err).NotTo(HaveOccurred())
		Expect(claim.GetAnnotations()).To(HaveKeyWithValue(platformv1beta1.AnnotationSandboxTemplateHash, "hash-2"))
	})

	It("ends the session when its claim's deadline has passed", func() {
		ma := sessionScopedAgent("sess-expire-"+randSuffix(), testWarmPoolName)
		s := newSession("sess-x-"+randSuffix(), ma)
		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: NewApplier(k8sClient, k8sClient.Scheme())}
		key := types.NamespacedName{Name: s.Name, Namespace: testDefaultNamespace}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		claim, err := getClaim(s)
		Expect(err).NotTo(HaveOccurred())
		pool, _, _ := unstructured.NestedString(claim.Object, "spec", "warmPoolRef", "name")
		Expect(pool).To(Equal(testWarmPoolName), "an explicit shared pool is used as-is")

		past, err := sandbox.BuildNamedTTLPatch(testDefaultNamespace, sandbox.SessionClaimName(s), time.Now().Add(-time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Patch(ctx, past, client.Apply, //nolint:staticcheck // same rationale as the reconciler's TTL patch
			client.FieldOwner(ttlFieldManager), client.ForceOwnership)).To(Succeed())

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		got := &platformv1beta1.AgentSession{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.EndedAt).NotTo(BeNil())
		_, err = getClaim(s)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(findCondition(got.Status.Conditions, platformv1beta1.ConditionSandboxReady).Message).To(ContainSubstring("TTL expired"))
	})

	It("keeps a session with a task running from going idle, and counts its tasks", func() {
		ma := sessionScopedAgent("sess-tasks-"+randSuffix(), testWarmPoolName)
		s := newSession("sess-t-"+randSuffix(), ma)
		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: NewApplier(k8sClient, k8sClient.Scheme())}
		key := types.NamespacedName{Name: s.Name, Namespace: testDefaultNamespace}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		By("a deadline about to pass, with a task the router saw start")
		soon, err := sandbox.BuildNamedTTLPatch(testDefaultNamespace, sandbox.SessionClaimName(s), time.Now().Add(30*time.Second))
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Patch(ctx, soon, client.Apply, //nolint:staticcheck // same rationale as the reconciler's TTL patch
			client.FieldOwner(ttlFieldManager), client.ForceOwnership)).To(Succeed())
		recorder := &GatewayExtProcSessionTaskRecorder{Client: k8sClient}
		recorder.Observe(ctx, testDefaultNamespace, s.Name, []sessionrouter.TaskState{{ID: "t1", State: "working"}, {ID: "t2", State: "submitted"}})

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		got := &platformv1beta1.AgentSession{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.ActiveTasks).To(BeEquivalentTo(2))
		claim, err := getClaim(s)
		Expect(err).NotTo(HaveOccurred())
		shutdown, _, _ := sandbox.ClaimShutdownTime(claim)
		Expect(shutdown).To(BeTemporally("~", time.Now().Add(600*time.Second), 5*time.Second), "a running task is activity")

		By("the tasks end: the count drops, the annotation goes, and the deadline stays where it was")
		recorder.Observe(ctx, testDefaultNamespace, s.Name, []sessionrouter.TaskState{{ID: "t1", State: "completed"}})
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(sessionActiveTasks(got)).To(Equal([]string{"t2"}))
		recorder.Observe(ctx, testDefaultNamespace, s.Name, []sessionrouter.TaskState{{ID: "t2", State: sessionrouter.StateGone}})
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Annotations).NotTo(HaveKey(platformv1beta1.AnnotationActiveTasks))
		Expect(got.Status.ActiveTasks).To(BeZero())
		claim, _ = getClaim(s)
		shutdown2, _, _ := sandbox.ClaimShutdownTime(claim)
		Expect(shutdown2).To(Equal(shutdown))
	})

	It("leaves agent-scoped sessions exactly as before: no claim, no condition", func() {
		ma := newSandboxTestAgent("sess-agentscope-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), WarmPool: testWarmPoolName}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		s := newSession("sess-plain-"+randSuffix(), ma)
		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: NewApplier(k8sClient, k8sClient.Scheme())}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: s.Name, Namespace: testDefaultNamespace}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(sessionMeteringRequeueInterval))
		_, err = getClaim(s)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		got := &platformv1beta1.AgentSession{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: s.Name, Namespace: testDefaultNamespace}, got)).To(Succeed())
		Expect(got.Status.Conditions).To(BeEmpty())
		Expect(got.Status.SandboxClaimRef).To(BeEmpty())
	})
})

// markHarnessReady records ma as Ready for its current spec, which a kagent session waits for.
func markHarnessReady(ma *platformv1beta1.ManagedAgent) {
	GinkgoHelper()
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), ma)).To(Succeed())
	setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionHarnessReady, metav1.ConditionTrue, "AgentReady", "")
	Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())
}

// fakeInstanceBroker stands in for kagent's SessionService at the reconciler-wiring level.
type fakeInstanceBroker struct {
	ready     bool
	instances map[string]instance.Instance
	deleted   []string
	// deleteErr, when set, is every Delete's answer (kagent refusing to delete).
	deleteErr error
}

func (f *fakeInstanceBroker) Create(_ context.Context, _, _, requestID string) (instance.Instance, error) {
	if !f.ready {
		return instance.Instance{}, instance.ErrNotReady
	}
	if in, ok := f.instances[requestID]; ok {
		return in, nil
	}
	in := instance.Instance{ID: "inst-" + requestID[:8], ContextID: "ctx", State: instance.StateCreating}
	f.instances[requestID] = in
	return in, nil
}

func (f *fakeInstanceBroker) Get(_ context.Context, id string) (instance.Instance, error) {
	for k, in := range f.instances {
		if in.ID == id {
			in.State = instance.StateReady
			f.instances[k] = in
			return in, nil
		}
	}
	return instance.Instance{ID: id, State: instance.StateGone}, nil
}

func (f *fakeInstanceBroker) Delete(_ context.Context, id string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleted = append(f.deleted, id)
	for k, in := range f.instances {
		if in.ID == id {
			delete(f.instances, k)
		}
	}
	return nil
}

var _ = Describe("AgentSessionReconciler kagent 1.0 Sessions (item 3)", func() {
	It("lets go of an instance kagent refuses to delete once the namespace is being deleted and the grace is spent", func() {
		ns := "abandon-" + randSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		s := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "stuck-sess", Namespace: ns, Finalizers: []string{kagentInstanceFinalizer}},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: "gone", ContextID: "ctx-stuck"},
		}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		s.Status.KagentInstanceID = "inst-stuck"
		Expect(k8sClient.Status().Update(ctx, s)).To(Succeed())
		refused := status.Error(codes.Aborted, "lifecycle operation 84d2 is pending; runtime effects may be unresolved: resource conflict")
		broker := &fakeInstanceBroker{instances: map[string]instance.Instance{}, deleteErr: fmt.Errorf("DeleteSession(inst-stuck): %w", refused)}
		now := time.Now()
		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Instances: broker,
			Kagent: KagentOptions{API: kagent.V1alpha3, Namespace: "kagent"}, Now: func() time.Time { return now }}
		key := types.NamespacedName{Name: s.Name, Namespace: ns}
		Expect(k8sClient.Delete(ctx, s)).To(Succeed())

		By("within the grace, and while the namespace stays, kagent's refusal holds the session")
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).To(MatchError(ContainSubstring("lifecycle operation")))
		now = now.Add(kagentInstanceAbandonGrace + time.Minute)
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).To(HaveOccurred(), "a namespace that is not going away keeps the instance worth deleting")

		By("once the namespace is being deleted, the finalizer lets go (envtest never finishes a namespace)")
		Expect(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &platformv1beta1.AgentSession{}))).To(BeTrue())

		By("kagent being unreachable is never a reason to let go")
		unreachable := status.Error(codes.Unavailable, "connection refused")
		ok, err := r.abandonInstance(ctx, &platformv1beta1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: ns,
			DeletionTimestamp: &metav1.Time{Time: now.Add(-time.Hour)}}}, unreachable)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse())
	})

	It("creates one kagent Session per session once the agent is ready, reports it, and deletes it with the session", func() {
		ma := newTestManagedAgent("v1-session-agent-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		s := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "v1-sess-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: ma.Name, ContextID: "ctx-v1"},
		}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		broker := &fakeInstanceBroker{instances: map[string]instance.Instance{}}
		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Instances: broker,
			Kagent: KagentOptions{API: kagent.V1alpha3, Namespace: "kagent"}}
		key := types.NamespacedName{Name: s.Name, Namespace: testDefaultNamespace}
		run := func() (*platformv1beta1.AgentSession, ctrl.Result) {
			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			got := &platformv1beta1.AgentSession{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			return got, res
		}

		got, _ := run() // finalizer
		Expect(got.Finalizers).To(ContainElement(kagentInstanceFinalizer))
		got, res := run()
		Expect(res.RequeueAfter).To(Equal(sessionClaimRequeueInterval))
		Expect(findCondition(got.Status.Conditions, platformv1beta1.ConditionHarnessReady).Reason).To(Equal("KagentAgentNotReady"))
		Expect(got.Status.KagentInstanceID).To(BeEmpty())

		By("kagent being ready is not enough while the agent is not Ready for its current spec")
		broker.ready = true
		got, _ = run()
		Expect(got.Status.KagentInstanceID).To(BeEmpty(), "a session made mid-move could be pinned to the old pool's revision")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ma), ma)).To(Succeed())
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionHarnessReady, metav1.ConditionTrue, "AgentReady", "")
		Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())

		got, _ = run()
		Expect(got.Status.KagentInstanceID).To(HavePrefix("inst-"))
		Expect(got.Status.WorkerPool).To(Equal("kagent-default"), "the pool the session was created against")
		Expect(findCondition(got.Status.Conditions, platformv1beta1.ConditionHarnessReady).Reason).To(Equal("KagentInstanceNotReady"))
		got, res = run()
		Expect(res.RequeueAfter).To(Equal(sessionMeteringRequeueInterval))
		Expect(findCondition(got.Status.Conditions, platformv1beta1.ConditionHarnessReady).Reason).To(Equal("KagentInstanceReady"))
		Expect(got.Status.Endpoint).To(Equal("grpc://kagent-controller.kagent.svc.cluster.local:8083"))
		Expect(broker.instances).To(HaveLen(1), "the same session never creates a second instance")

		By("deleting the session deletes the instance through the finalizer")
		id := got.Status.KagentInstanceID
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(broker.deleted).To(ContainElement(id))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &platformv1beta1.AgentSession{}))).To(BeTrue())
	})

	It("mints the session's LiteLLM key into an owned Secret before the instance, and deletes both with the session", func() {
		srv, keys := fakeLiteLLMKeyServer()
		defer srv.Close()
		ma := newTestManagedAgent("v1-keyed-agent-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		markHarnessReady(ma)
		s := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "v1-keyed-sess-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: ma.Name, ContextID: "ctx-k"},
		}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		broker := &fakeInstanceBroker{instances: map[string]instance.Instance{}, ready: true}
		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Instances: broker,
			Kagent:  KagentOptions{API: kagent.V1alpha3, Namespace: "kagent"},
			LiteLLM: litellm.NewClient(srv.URL, "sk-test", nil)}
		key := types.NamespacedName{Name: s.Name, Namespace: testDefaultNamespace}
		for range 3 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
		got := &platformv1beta1.AgentSession{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.LiteLLMKeySecretRef).To(Equal(s.Name + "-litellm-key"))
		alias := litellm.SessionKeyAlias(testDefaultNamespace, ma.Name, s.Name)
		Expect(*keys).To(HaveKey(alias))
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: got.Status.LiteLLMKeySecretRef}, secret)).To(Succeed())
		Expect(string(secret.Data[kagent.APIKeySecretKey])).To(Equal((*keys)[alias]))
		Expect(secret.OwnerReferences).To(HaveLen(1))
		Expect(got.Status.KagentInstanceID).To(HavePrefix("inst-"))
		minted := len(*keys)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(*keys).To(HaveLen(minted), "a repeat reconcile mints nothing")

		By("deleting the session deletes the key and its Secret")
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(*keys).NotTo(HaveKey(alias))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: s.Name + "-litellm-key"}, secret))).To(BeTrue())
	})

	It("revokes the session's model key while the agent's provider is denied, and re-mints it once allowed (M23a)", func() {
		srv, keys := fakeLiteLLMKeyServer()
		defer srv.Close()
		ma := newTestManagedAgent("v1-denied-agent-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		markHarnessReady(ma)
		s := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "v1-denied-sess-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: ma.Name, ContextID: "ctx-d"},
		}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		broker := &fakeInstanceBroker{instances: map[string]instance.Instance{}, ready: true}
		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Instances: broker,
			Kagent:  KagentOptions{API: kagent.V1alpha3, Namespace: "kagent"},
			LiteLLM: litellm.NewClient(srv.URL, "sk-test", nil)}
		key := types.NamespacedName{Name: s.Name, Namespace: testDefaultNamespace}
		reconcileTwice := func() {
			for range 2 {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
			}
		}
		reconcileTwice()
		alias := litellm.SessionKeyAlias(testDefaultNamespace, ma.Name, s.Name)
		Expect(*keys).To(HaveKey(alias))
		first := (*keys)[alias]

		By("the agent's provider is denied: the session key is deleted with its Secret")
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionModelReady, metav1.ConditionFalse, reasonProviderPolicyDenied, "residency")
		Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())
		reconcileTwice()
		Expect(*keys).NotTo(HaveKey(alias))
		got := &platformv1beta1.AgentSession{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.LiteLLMKeySecretRef).To(BeEmpty())
		Expect(got.Status.Endpoint).To(BeEmpty(), "the router holds the session's calls rather than bridge them keyless")
		Expect(meta.FindStatusCondition(got.Status.Conditions, platformv1beta1.ConditionHarnessReady).Reason).To(Equal(reasonProviderPolicyDenied))

		By("allowed again: a fresh key is minted")
		setCondition(&ma.Status.Conditions, ma.Generation, platformv1beta1.ConditionModelReady, metav1.ConditionTrue, "ModelConfigAccepted", "")
		Expect(k8sClient.Status().Update(ctx, ma)).To(Succeed())
		reconcileTwice()
		Expect(*keys).To(HaveKey(alias))
		Expect((*keys)[alias]).NotTo(Equal(first), "the revoked key is never handed out again")
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Endpoint).NotTo(BeEmpty())
	})

	It("does nothing for a sandboxed agent, whose sessions run in its sandbox", func() {
		ma := newTestManagedAgent("sandboxed-session-agent-" + randSuffix())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		ma.Spec.Harness = platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeCustom, Image: testHarnessEchoImage}
		ma.Spec.Sandbox.Enabled = ptr.To(true)
		Expect(k8sClient.Update(ctx, ma)).To(Succeed())
		s := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "sandboxed-sess-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: ma.Name},
		}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, s) })
		broker := &fakeInstanceBroker{ready: true, instances: map[string]instance.Instance{}}
		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Instances: broker, Kagent: KagentOptions{API: kagent.V1alpha3}}
		key := types.NamespacedName{Name: s.Name, Namespace: testDefaultNamespace}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		got := &platformv1beta1.AgentSession{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Finalizers).To(BeEmpty())
		Expect(broker.instances).To(BeEmpty())
	})

	It("runs nothing for a conversation with an External agent, which lives off the platform", func() {
		ma := &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "external-session-agent-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ManagedAgentSpec{Harness: platformv1beta1.HarnessSpec{
				Type: platformv1beta1.HarnessTypeExternal, External: &platformv1beta1.ExternalHarness{URL: "https://partner.example/a2a/"}}},
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		s := &platformv1beta1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "external-sess-" + randSuffix(), Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.AgentSessionSpec{AgentRef: ma.Name, ContextID: "c1"},
		}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, s) })
		broker := &fakeInstanceBroker{ready: true, instances: map[string]instance.Instance{}}
		r := &AgentSessionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Instances: broker,
			Applier: NewApplier(k8sClient, k8sClient.Scheme()), Kagent: KagentOptions{API: kagent.V1alpha3}}
		key := types.NamespacedName{Name: s.Name, Namespace: testDefaultNamespace}
		for range 2 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
		got := &platformv1beta1.AgentSession{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Finalizers).To(BeEmpty(), "no kagent instance to release")
		Expect(broker.instances).To(BeEmpty())
		Expect(got.Status.SandboxClaimRef).To(BeEmpty())
		Expect(got.Status.KagentInstanceID).To(BeEmpty())
	})
})
