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
	"encoding/json"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/pipelinerunner/argo"
)

// AgentWorkflowReconciler's own envtest suite drives the REAL *argo.Runner against a real
// (envtest) API server — unlike ModelArtifact/ModelBuildReconciler's own tests, which fake
// pipelinerunner.Runner entirely: AgentWorkflowReconciler needs SubmitInline/Resume/Nodes,
// Argo-specific extensions that only exist on the concrete *argo.Runner, not the shared
// interface those two reconcilers depend on — there is no narrower interface to fake here.
// Argo's own Workflow CRD is already vendored for envtest (test/crds/external/
// argo-workflows.yaml) precisely for this reason, but Argo's own CONTROLLER obviously isn't
// running — every node/phase transition a real Argo installation would drive is instead
// applied by hand, via a raw status patch, exactly mirroring pkg/pipelinerunner/argo's own
// unit-test technique (see findSuspendedNodeID/buildResumePatch's tests) one layer up.

// patchWorkflowStatus merge-patches wf's status.nodes/status.phase directly against the API
// server — the stand-in for "Argo's own controller reconciled a step" this whole suite
// relies on.
func patchWorkflowStatus(wf *unstructured.Unstructured, nodes map[string]any, phase string) {
	status := map[string]any{}
	if len(nodes) > 0 {
		status["nodes"] = nodes
	}
	if phase != "" {
		status["phase"] = phase
	}
	patch, err := json.Marshal(map[string]any{"status": status})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient.Patch(ctx, wf, client.RawPatch(types.MergePatchType, patch))).To(Succeed())
}

// findWorkflowByOwner is this suite's own read-side counterpart to Runner.FindByOwner —
// used to fetch the compiled Workflow back out so a test can patch its status or assert on
// its spec.
func findWorkflowByOwner(awName string) *unstructured.Unstructured {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(argo.WorkflowListGVK)
	Expect(k8sClient.List(ctx, list,
		client.InNamespace(argo.DefaultNamespace),
		client.MatchingLabels{
			platformv1beta1.LabelOwnerKind: "AgentWorkflow",
			platformv1beta1.LabelOwnerName: awName,
		},
	)).To(Succeed())
	Expect(list.Items).To(HaveLen(1), "expected exactly one compiled Workflow for AgentWorkflow %q", awName)
	return &list.Items[0]
}

var _ = Describe("AgentWorkflowReconciler", func() {
	var reconciler *AgentWorkflowReconciler

	BeforeEach(func() {
		// argo.DefaultNamespace ("agentidp-pipelines") isn't created by anything else in
		// this suite — envtest doesn't enforce namespace pre-existence via the
		// NamespaceLifecycle admission plugin the way a real cluster does, but creating it
		// for real keeps this suite honest about the actual deployed shape (the chart
		// always creates this namespace).
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: argo.DefaultNamespace}}
		err := k8sClient.Create(ctx, ns)
		if err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}

		reconciler = &AgentWorkflowReconciler{
			Client:           k8sClient,
			Scheme:           k8sClient.Scheme(),
			Runner:           &argo.Runner{Client: k8sClient},
			A2ACallerImage:   "ghcr.io/intutic/a2acaller:test",
			GatewayName:      "agentidp-gateway",
			GatewayNamespace: "agentidp-system",
		}
	})

	newWorkflow := func(name string, steps ...platformv1beta1.AgentWorkflowStep) *platformv1beta1.AgentWorkflow {
		aw := &platformv1beta1.AgentWorkflow{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testDefaultNamespace},
			Spec:       platformv1beta1.AgentWorkflowSpec{Steps: steps},
		}
		Expect(k8sClient.Create(ctx, aw)).To(Succeed())
		return aw
	}

	reconcileTwice := func(name string) *platformv1beta1.AgentWorkflow {
		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: name}
		// First pass only adds the finalizer (matches every other reconciler's own
		// convention — see e.g. ToolBindingReconciler.Reconcile).
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		// Second pass actually compiles+submits.
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &platformv1beta1.AgentWorkflow{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		return got
	}

	It("compiles and submits a Workflow carrying the right owner labels on first reconcile", func() {
		suffix := randSuffix()
		name := "aw-submit-" + suffix
		aw := newWorkflow(name, platformv1beta1.AgentWorkflowStep{
			Name: "only-step", AgentRef: "some-agent", Input: "do the thing",
		})
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, aw) })

		got := reconcileTwice(name)
		Expect(got.Status.WorkflowRef).NotTo(BeEmpty())
		Expect(string(got.Status.Phase)).To(Equal("Pending"))
		Expect(conditionStatus(got.Status.Conditions, conditionAgentWorkflowSubmitted)).To(Equal(metav1.ConditionTrue))

		wf := findWorkflowByOwner(name)
		Expect(wf.GetLabels()[platformv1beta1.LabelOwnerNamespace]).To(Equal(testDefaultNamespace))
		Expect(wf.GetLabels()[platformv1beta1.LabelManaged]).To(Equal("true"))
		Expect(wf.GetLabels()[platformv1beta1.LabelOwnerUID]).To(Equal(string(got.UID)))
		Expect(wf.GetName()).To(Equal(got.Status.WorkflowRef))
	})

	It("submits a genuinely fresh Workflow for a recreated AgentWorkflow, never reattaching to a same-named predecessor's stale run", func() {
		// Real, live-found bug (M19 e2e): reconcileDelete never hard-deletes the Workflow
		// it submitted (only cancels it), so a same-named AgentWorkflow recreated before
		// Argo's own TTL/retention GCs that stale run must not silently reattach to it via
		// a (kind, namespace, name)-only label match — see findOwnedWorkflow's own doc.
		suffix := randSuffix()
		name := "aw-recreate-" + suffix
		step := platformv1beta1.AgentWorkflowStep{Name: "only-step", AgentRef: "some-agent", Input: "do the thing"}

		first := newWorkflow(name, step)
		gotFirst := reconcileTwice(name)
		firstWfName := gotFirst.Status.WorkflowRef
		Expect(firstWfName).NotTo(BeEmpty())

		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: name}
		Expect(k8sClient.Delete(ctx, first)).To(Succeed())
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key, &platformv1beta1.AgentWorkflow{}))
		}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())

		// The first run's Workflow is now cancelled but still very much present in etcd —
		// exactly the leftover state a real cluster would have before Argo's own TTL GC
		// eventually removes it.
		staleWf := &unstructured.Unstructured{}
		staleWf.SetGroupVersionKind(argo.WorkflowGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: argo.DefaultNamespace, Name: firstWfName}, staleWf)).To(Succeed())
		shutdown, _, _ := unstructured.NestedString(staleWf.Object, "spec", "shutdown")
		Expect(shutdown).To(Equal("Terminate"))

		second := newWorkflow(name, step)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, second) })
		Expect(second.UID).NotTo(Equal(first.UID), "the recreated object must carry a genuinely fresh UID")

		gotSecond := reconcileTwice(name)
		Expect(gotSecond.Status.WorkflowRef).NotTo(BeEmpty())
		Expect(gotSecond.Status.WorkflowRef).NotTo(Equal(firstWfName),
			"a recreated AgentWorkflow must submit a fresh Workflow, not reattach to its predecessor's cancelled one")

		freshWf := &unstructured.Unstructured{}
		freshWf.SetGroupVersionKind(argo.WorkflowGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: argo.DefaultNamespace, Name: gotSecond.Status.WorkflowRef}, freshWf)).To(Succeed())
		freshShutdown, _, _ := unstructured.NestedString(freshWf.Object, "spec", "shutdown")
		Expect(freshShutdown).To(BeEmpty(), "the fresh Workflow must not already be cancelled")
	})

	It("mirrors a step's own phase/output/session once Argo reports its node as Succeeded", func() {
		suffix := randSuffix()
		name := "aw-mirror-" + suffix
		aw := newWorkflow(name, platformv1beta1.AgentWorkflowStep{
			Name: "only-step", AgentRef: "some-agent", Input: "do the thing",
		})
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, aw) })
		reconcileTwice(name)

		wf := findWorkflowByOwner(name)
		patchWorkflowStatus(wf, map[string]any{
			wf.GetName() + "-only-step": map[string]any{
				"id":          wf.GetName() + "-only-step",
				"name":        wf.GetName() + ".only-step",
				"displayName": "only-step",
				"type":        "Pod",
				"phase":       "Succeeded",
				"startedAt":   "2026-08-31T10:00:00Z",
				"finishedAt":  "2026-08-31T10:00:05Z",
				"outputs": map[string]any{
					"parameters": []any{map[string]any{"name": "output", "value": "the real answer"}},
				},
			},
		}, "Succeeded")

		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: name}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		got := &platformv1beta1.AgentWorkflow{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(string(got.Status.Phase)).To(Equal("Succeeded"))
		Expect(got.Status.Steps).To(HaveLen(1))
		Expect(got.Status.Steps[0].Phase).To(Equal(stepPhaseSucceeded))
		Expect(got.Status.Steps[0].OutputSummary).To(Equal("the real answer"))
		Expect(got.Status.Steps[0].SessionRef).NotTo(BeEmpty())
	})

	// A finished workflow whose Argo Workflow was pruned must not call its agents again.
	It("never submits a second Workflow once the run finished and was pruned", func() {
		name := "aw-pruned-" + randSuffix()
		aw := newWorkflow(name, platformv1beta1.AgentWorkflowStep{
			Name: "only-step", AgentRef: "some-agent", Input: "do the thing",
		})
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, aw) })
		reconcileTwice(name)

		wf := findWorkflowByOwner(name)
		patchWorkflowStatus(wf, nil, "Succeeded")
		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: name}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		got := &platformv1beta1.AgentWorkflow{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(string(got.Status.Phase)).To(Equal("Succeeded"))

		Expect(k8sClient.Delete(ctx, wf)).To(Succeed()) // Argo pruned the finished Workflow
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(argo.WorkflowListGVK)
		Expect(k8sClient.List(ctx, list, client.InNamespace(argo.DefaultNamespace),
			client.MatchingLabels{platformv1beta1.LabelOwnerName: name})).To(Succeed())
		Expect(list.Items).To(BeEmpty(), "a finished workflow called its agents again")
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(string(got.Status.Phase)).To(Equal("Succeeded"))
	})

	Context("with an approval-gated second step", func() {
		suspendGate := func(name string) (*platformv1beta1.AgentWorkflow, *unstructured.Unstructured) {
			policy := &platformv1beta1.ApprovalPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "gate-policy-" + name, Namespace: testDefaultNamespace},
				Spec:       platformv1beta1.ApprovalPolicySpec{Match: platformv1beta1.ApprovalMatch{ToolPatterns: []string{"*"}}},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, policy) })

			aw := newWorkflow(name,
				platformv1beta1.AgentWorkflowStep{Name: "plan", AgentRef: "planner", Input: "plan it"},
				platformv1beta1.AgentWorkflowStep{
					Name: "execute", AgentRef: "executor", Dependencies: []string{"plan"}, Input: "execute it",
					ApprovalGate: &platformv1beta1.AgentWorkflowApprovalGate{PolicyRef: policy.Name},
				},
			)
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, aw) })
			reconcileTwice(name)

			wf := findWorkflowByOwner(name)
			patchWorkflowStatus(wf, map[string]any{
				wf.GetName() + "-plan": map[string]any{
					"id": wf.GetName() + "-plan", "name": wf.GetName() + ".plan",
					"displayName": "plan", "type": "Pod", "phase": "Succeeded",
					"outputs": map[string]any{"parameters": []any{map[string]any{"name": "output", "value": "planned"}}},
				},
				wf.GetName() + "-gate": map[string]any{
					"id": wf.GetName() + "-gate", "name": wf.GetName() + ".execute-approval",
					"displayName": "execute-approval", "type": "Suspend", "phase": "Running",
				},
			}, "Running")

			key := types.NamespacedName{Namespace: testDefaultNamespace, Name: name}
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			got := &platformv1beta1.AgentWorkflow{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			return got, wf
		}

		It("creates an ApprovalRequest the moment the gate's suspend node is observed running", func() {
			suffix := randSuffix()
			got, _ := suspendGate("aw-gate-" + suffix)

			Expect(got.Status.Steps).To(HaveLen(2))
			execStatus := got.Status.Steps[1]
			Expect(execStatus.Phase).To(Equal(stepPhaseAwaitingApproval))
			Expect(execStatus.ApprovalRequestRef).NotTo(BeEmpty())

			ar := &platformv1beta1.ApprovalRequest{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testDefaultNamespace, Name: execStatus.ApprovalRequestRef}, ar)).To(Succeed())
			Expect(ar.Spec.Subject.Kind).To(Equal("WorkflowStep"))
			Expect(ar.Spec.Subject.WorkflowRef).To(Equal(got.Name))
			Expect(ar.Spec.Subject.Step).To(Equal("execute"))
			Expect(ar.Spec.AgentRef).To(Equal("executor"))
		})

		It("resumes the suspended node once the ApprovalRequest reaches Approved", func() {
			suffix := randSuffix()
			name := "aw-approve-" + suffix
			got, wf := suspendGate(name)
			execStatus := got.Status.Steps[1]

			ar := &platformv1beta1.ApprovalRequest{}
			arKey := types.NamespacedName{Namespace: testDefaultNamespace, Name: execStatus.ApprovalRequestRef}
			Expect(k8sClient.Get(ctx, arKey, ar)).To(Succeed())
			ar.Status.Phase = platformv1beta1.ApprovalPhaseApproved
			Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

			key := types.NamespacedName{Namespace: testDefaultNamespace, Name: name}
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			gotWf := &unstructured.Unstructured{}
			gotWf.SetGroupVersionKind(argo.WorkflowGVK)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wf), gotWf)).To(Succeed())
			phase, _, _ := unstructured.NestedString(gotWf.Object, "status", "nodes", wf.GetName()+"-gate", "phase")
			Expect(phase).To(Equal("Succeeded"), "Resume should have flipped the gate node's phase")
		})

		It("cancels the whole Workflow once the ApprovalRequest reaches Denied", func() {
			suffix := randSuffix()
			name := "aw-deny-" + suffix
			got, wf := suspendGate(name)
			execStatus := got.Status.Steps[1]

			ar := &platformv1beta1.ApprovalRequest{}
			arKey := types.NamespacedName{Namespace: testDefaultNamespace, Name: execStatus.ApprovalRequestRef}
			Expect(k8sClient.Get(ctx, arKey, ar)).To(Succeed())
			ar.Status.Phase = platformv1beta1.ApprovalPhaseDenied
			Expect(k8sClient.Status().Update(ctx, ar)).To(Succeed())

			key := types.NamespacedName{Namespace: testDefaultNamespace, Name: name}
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			gotAw := &platformv1beta1.AgentWorkflow{}
			Expect(k8sClient.Get(ctx, key, gotAw)).To(Succeed())
			Expect(gotAw.Status.Steps[1].Phase).To(Equal(stepPhaseFailed))

			gotWf := &unstructured.Unstructured{}
			gotWf.SetGroupVersionKind(argo.WorkflowGVK)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wf), gotWf)).To(Succeed())
			shutdown, _, _ := unstructured.NestedString(gotWf.Object, "spec", "shutdown")
			Expect(shutdown).To(Equal("Terminate"), "a Deny should cancel the whole underlying Workflow")
		})
	})

	It("cancels the underlying Workflow and removes the finalizer on delete", func() {
		suffix := randSuffix()
		name := "aw-delete-" + suffix
		aw := newWorkflow(name, platformv1beta1.AgentWorkflowStep{
			Name: "only-step", AgentRef: "some-agent", Input: "do the thing",
		})
		reconcileTwice(name)
		wf := findWorkflowByOwner(name)

		Expect(k8sClient.Delete(ctx, aw)).To(Succeed())
		key := types.NamespacedName{Namespace: testDefaultNamespace, Name: name}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key, &platformv1beta1.AgentWorkflow{}))
		}, 5*time.Second, 100*time.Millisecond).Should(BeTrue(), "AgentWorkflow should be gone once its finalizer is removed")

		gotWf := &unstructured.Unstructured{}
		gotWf.SetGroupVersionKind(argo.WorkflowGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wf), gotWf)).To(Succeed())
		shutdown, _, _ := unstructured.NestedString(gotWf.Object, "spec", "shutdown")
		Expect(shutdown).To(Equal("Terminate"))
	})
})
