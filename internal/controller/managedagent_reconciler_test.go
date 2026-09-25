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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
)

// recordingSubReconciler is a fake SubReconciler used to assert fan-out/teardown ordering
// without depending on any real sub-reconciler implementation.
type recordingSubReconciler struct {
	name     string
	condType string
	calls    *[]string
	outcome  subreconcilers.Outcome
	err      error
	// teardownErr is returned by Teardown.
	teardownErr error
}

func (r recordingSubReconciler) Name() string          { return r.name }
func (r recordingSubReconciler) ConditionType() string { return r.condType }

func (r recordingSubReconciler) Reconcile(_ context.Context, _ *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	*r.calls = append(*r.calls, "reconcile:"+r.name)
	return r.outcome, r.err
}

func (r recordingSubReconciler) Teardown(_ context.Context, _ *platformv1beta1.ManagedAgent) error {
	*r.calls = append(*r.calls, "teardown:"+r.name)
	return r.teardownErr
}

func recordingSubReconcilers(calls *[]string, outcome subreconcilers.Outcome) map[string]subreconcilers.SubReconciler {
	condTypes := map[string]string{
		facetModel:     platformv1beta1.ConditionModelReady,
		facetHarness:   platformv1beta1.ConditionHarnessReady,
		facetSandbox:   platformv1beta1.ConditionSandboxReady,
		facetGuardrail: platformv1beta1.ConditionGuardrailReady,
		facetGateway:   platformv1beta1.ConditionGatewayReady,
		facetNetwork:   platformv1beta1.ConditionNetworkReady,
		facetTelemetry: platformv1beta1.ConditionTelemetryReady,
	}
	out := map[string]subreconcilers.SubReconciler{}
	for name, condType := range condTypes {
		out[name] = recordingSubReconciler{name: name, condType: condType, calls: calls, outcome: outcome}
	}
	return out
}

var _ = Describe("ManagedAgentReconciler", func() {
	var (
		calls []string
		key   types.NamespacedName
	)

	BeforeEach(func() {
		calls = nil
		key = types.NamespacedName{Name: "reconciler-fanout-" + randSuffix(), Namespace: testDefaultNamespace}
	})

	newAgent := func(name string) *platformv1beta1.ManagedAgent {
		return &platformv1beta1.ManagedAgent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: platformv1beta1.ManagedAgentSpec{
				Harness: platformv1beta1.HarnessSpec{Type: platformv1beta1.HarnessTypeDeclarative},
				Model: platformv1beta1.ModelSpec{
					Backend:  platformv1beta1.ModelBackendExternalAPI,
					Provider: testProviderAnthropic,
					Model:    testModelName,
				},
			},
		}
	}

	It("reconciles sub-reconcilers in the documented forward order and stamps conditions", func() {
		ma := newAgent(key.Name)
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &ManagedAgentReconciler{
			Client:         k8sClient,
			Scheme:         k8sClient.Scheme(),
			SubReconcilers: recordingSubReconcilers(&calls, subreconcilers.Reconciled("Ok")),
		}

		// First pass only adds the finalizer (per design: requeue rather than continue
		// with a stale object).
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(BeEmpty())

		// Second pass runs the sub-reconcilers.
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal([]string{
			"reconcile:model", "reconcile:harness", "reconcile:sandbox",
			"reconcile:guardrail", "reconcile:gateway", "reconcile:network", "reconcile:telemetry",
		}))

		got := &platformv1beta1.ManagedAgent{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(conditionTrue(got.Status.Conditions, platformv1beta1.ConditionReady)).To(BeTrue())
		Expect(got.Status.Phase).To(Equal(platformv1beta1.PhaseReady))
		Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
	})

	It("tears down sub-reconcilers in the documented (non-reversed) order on delete", func() {
		ma := newAgent(key.Name)
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())

		r := &ManagedAgentReconciler{
			Client:         k8sClient,
			Scheme:         k8sClient.Scheme(),
			SubReconcilers: recordingSubReconcilers(&calls, subreconcilers.Reconciled("Ok")),
		}
		// Add finalizer, then run sub-reconcilers once so the object is in a normal state.
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		calls = nil // only care about teardown-phase ordering from here

		Expect(k8sClient.Delete(ctx, ma)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(calls).To(Equal([]string{
			"teardown:guardrail", "teardown:network", "teardown:gateway", "teardown:sandbox",
			"teardown:harness", "teardown:model", "teardown:telemetry",
		}))

		got := &platformv1beta1.ManagedAgent{}
		err = k8sClient.Get(ctx, key, got)
		Expect(client.IgnoreNotFound(err)).To(Succeed())
		Expect(err).To(HaveOccurred(), "object should be gone once the finalizer is removed")
	})

	It("completes deletion when a facet's upstream kind isn't installed, but not on other teardown errors", func() {
		ma := newAgent(key.Name)
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		subs := recordingSubReconcilers(&calls, subreconcilers.Reconciled("Ok"))
		harness := subs[facetHarness].(recordingSubReconciler)
		harness.teardownErr = fmt.Errorf("deleting kagent Agent: %w",
			&meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "kagent.dev", Kind: "Agent"}, SearchedVersions: []string{"v1alpha2"}})
		subs[facetHarness] = harness
		r := &ManagedAgentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), SubReconcilers: subs}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Delete(ctx, ma)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, &platformv1beta1.ManagedAgent{})).NotTo(Succeed(), "finalizer must clear")

		By("any other teardown error still blocks deletion")
		blocked := newAgent("teardown-blocked-" + randSuffix())
		Expect(k8sClient.Create(ctx, blocked)).To(Succeed())
		blockedKey := types.NamespacedName{Namespace: blocked.Namespace, Name: blocked.Name}
		harness.teardownErr = errors.New("apiserver unavailable")
		subs[facetHarness] = harness
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: blockedKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Delete(ctx, blocked)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: blockedKey})
		Expect(err).To(MatchError(ContainSubstring("apiserver unavailable")))
		Expect(k8sClient.Get(ctx, blockedKey, &platformv1beta1.ManagedAgent{})).To(Succeed())
		harness.teardownErr = nil
		subs[facetHarness] = harness
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: blockedKey})
		Expect(err).NotTo(HaveOccurred())
	})

	It("is idempotent across repeated reconciles with no spurious status churn", func() {
		ma := newAgent(key.Name)
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		r := &ManagedAgentReconciler{
			Client:         k8sClient,
			Scheme:         k8sClient.Scheme(),
			SubReconcilers: recordingSubReconcilers(&calls, subreconcilers.Reconciled("Ok")),
		}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		first := &platformv1beta1.ManagedAgent{}
		Expect(k8sClient.Get(ctx, key, first)).To(Succeed())
		firstConditions := first.Status.Conditions

		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		second := &platformv1beta1.ManagedAgent{}
		Expect(k8sClient.Get(ctx, key, second)).To(Succeed())

		Expect(second.Status.Conditions).To(HaveLen(len(firstConditions)))
		for i := range firstConditions {
			Expect(second.Status.Conditions[i].Type).To(Equal(firstConditions[i].Type))
			Expect(second.Status.Conditions[i].Status).To(Equal(firstConditions[i].Status))
			// LastTransitionTime must NOT advance on a no-op reconcile — this is exactly
			// the SSA/condition-flapping bug class the implementation plan calls out.
			Expect(second.Status.Conditions[i].LastTransitionTime).To(Equal(firstConditions[i].LastTransitionTime))
		}
	})

	It("reports Hibernated, not Failed, while the sandbox facet says its sandbox is suspended or resuming", func() {
		ma := newAgent(key.Name)
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		hibernating := recordingSubReconcilers(&calls, subreconcilers.Reconciled("Ok"))
		hibernating[facetSandbox] = recordingSubReconciler{
			name: facetSandbox, condType: platformv1beta1.ConditionSandboxReady, calls: &calls,
			outcome: subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reasonSandboxSuspended, Message: "idle"},
		}
		r := &ManagedAgentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), SubReconcilers: hibernating}
		for range 2 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
		got := &platformv1beta1.ManagedAgent{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(platformv1beta1.PhaseHibernated))
		Expect(conditionReason(got.Status.Conditions, platformv1beta1.ConditionReady)).To(Equal(reasonSandboxSuspended))

		By("resuming keeps the phase until the claim is Ready again")
		hibernating[facetSandbox] = recordingSubReconciler{
			name: facetSandbox, condType: platformv1beta1.ConditionSandboxReady, calls: &calls,
			outcome: subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reasonSandboxResuming, Message: "waking"},
		}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(platformv1beta1.PhaseHibernated))

		r.SubReconcilers = recordingSubReconcilers(&calls, subreconcilers.Reconciled("Ok"))
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(platformv1beta1.PhaseReady))
	})

	It("reports Failed via anySubConditionFailed without blocking recovery", func() {
		ma := newAgent(key.Name)
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })

		failing := recordingSubReconcilers(&calls, subreconcilers.Reconciled("Ok"))
		failing[facetModel] = recordingSubReconciler{
			name: facetModel, condType: platformv1beta1.ConditionModelReady, calls: &calls,
			err: errBoom,
		}

		r := &ManagedAgentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), SubReconcilers: failing}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).To(HaveOccurred())

		got := &platformv1beta1.ManagedAgent{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(platformv1beta1.PhaseFailed))
		Expect(conditionStatus(got.Status.Conditions, platformv1beta1.ConditionModelReady)).To(Equal(metav1.ConditionFalse))

		// Recovery: fix the failing sub-reconciler and reconcile again.
		r.SubReconcilers = recordingSubReconcilers(&calls, subreconcilers.Reconciled("Ok"))
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		recovered := &platformv1beta1.ManagedAgent{}
		Expect(k8sClient.Get(ctx, key, recovered)).To(Succeed())
		Expect(recovered.Status.Phase).To(Equal(platformv1beta1.PhaseReady))
	})
})

var errBoom = &boomError{}

type boomError struct{}

func (*boomError) Error() string { return "boom" }

var suffixCounter int

// randSuffix produces distinct object names across specs in this file. A simple
// incrementing counter is fine — envtest specs in one Describe block run sequentially, and
// Ginkgo's own randomization operates at the spec level, not by re-entering this counter.
func randSuffix() string {
	suffixCounter++
	return fmt.Sprintf("%d", suffixCounter)
}
