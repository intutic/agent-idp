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
	"time"

	"k8s.io/utils/ptr"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/sandbox"
)

// GKE Pod Snapshots are driven by hand here, the way the stand-in CRDs allow: the trigger's
// status.snapshotCreated, the PodSnapshot's Ready condition and the restored pod's PodRestored
// condition are what GKE would set. The GKE lane (M5d) runs the real thing.
var _ = Describe("SandboxReconciler hibernation=Snapshot", func() {
	applier := &Applier{}
	BeforeEach(func() {
		applier.Client = k8sClient
		applier.Scheme = k8sClient.Scheme()
	})

	// ready brings up a Snapshot agent with a Ready, adopted Sandbox and returns the reconciler,
	// its clock, the Sandbox's name and the Sandbox's creation time.
	type harnessState struct {
		ma      *platformv1beta1.ManagedAgent
		r       *SandboxReconciler
		clock   *time.Time
		sandbox string
		created time.Time
	}
	ready := func(storageConfig string, runtime ...string) harnessState {
		ma := newSandboxTestAgent("snap-" + randSuffix())
		ma.Spec.Sandbox = platformv1beta1.SandboxSpec{Enabled: ptr.To(true), TTLSeconds: 60, Hibernation: platformv1beta1.SandboxHibernationSnapshot}
		if len(runtime) > 0 {
			ma.Spec.Sandbox.Runtime = runtime[0]
		}
		Expect(k8sClient.Create(ctx, ma)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ma) })
		clock := time.Now()
		r := &SandboxReconciler{KagentAPI: kagent.V1alpha3, Client: k8sClient, Applier: applier,
			SnapshotStorageConfig: storageConfig, Now: func() time.Time { return clock }}
		_, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		claim := &unstructured.Unstructured{}
		claim.SetGroupVersionKind(sandbox.SandboxClaimGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.ClaimName(ma)}, claim)).To(Succeed())
		simulateSandboxAdoption(claim, ma.Name+".default.svc.cluster.local")
		name, _ := sandbox.ClaimSandboxName(claim)
		outcome, err := r.Reconcile(ctx, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("SandboxClaimReady"))
		sb := &unstructured.Unstructured{}
		sb.SetGroupVersionKind(sandbox.SandboxGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: name}, sb)).To(Succeed())
		return harnessState{ma: ma, r: r, clock: &clock, sandbox: name, created: sb.GetCreationTimestamp().Time}
	}
	mode := func(h harnessState) string {
		sb := &unstructured.Unstructured{}
		sb.SetGroupVersionKind(sandbox.SandboxGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.ma.Namespace, Name: h.sandbox}, sb)).To(Succeed())
		return sandbox.SandboxOperatingMode(sb)
	}
	memory := func(h harnessState) *metav1.Condition {
		return meta.FindStatusCondition(h.ma.Status.Conditions, platformv1beta1.ConditionSandboxMemory)
	}
	trigger := func(h harnessState) *unstructured.Unstructured {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(sandbox.PodSnapshotManualTriggerGVK)
		Expect(k8sClient.List(ctx, list, client.InNamespace(h.ma.Namespace), client.MatchingLabels{platformv1beta1.LabelAgent: h.ma.Name})).To(Succeed())
		var newest *unstructured.Unstructured
		for i := range list.Items {
			if newest == nil || list.Items[i].GetName() > newest.GetName() {
				newest = &list.Items[i]
			}
		}
		return newest
	}
	// snapshot plays GKE: the trigger names a PodSnapshot, which becomes Ready.
	snapshot := func(h harnessState, t *unstructured.Unstructured, name string) {
		Expect(unstructured.SetNestedField(t.Object, name, "status", "snapshotCreated", "name")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, t)).To(Succeed())
		ps := &unstructured.Unstructured{}
		ps.SetGroupVersionKind(sandbox.PodSnapshotGVK)
		ps.SetNamespace(h.ma.Namespace)
		ps.SetName(name)
		Expect(unstructured.SetNestedField(ps.Object, sandbox.PodSnapshotPolicyName, "spec", "policyName")).To(Succeed())
		Expect(k8sClient.Create(ctx, ps)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })
		Expect(unstructured.SetNestedSlice(ps.Object, []any{map[string]any{"type": "Ready", "status": "True", "reason": "Ready", "message": "",
			"lastTransitionTime": time.Now().UTC().Format(time.RFC3339)}}, "status", "conditions")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, ps)).To(Succeed())
	}
	suspendSettles := func(h harnessState, at time.Time) {
		sb := &unstructured.Unstructured{}
		sb.SetGroupVersionKind(sandbox.SandboxGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.ma.Namespace, Name: h.sandbox}, sb)).To(Succeed())
		Expect(unstructured.SetNestedSlice(sb.Object, []any{map[string]any{"type": "Suspended", "status": "True", "reason": "PodTerminated", "message": "",
			"lastTransitionTime": at.UTC().Format(time.RFC3339)}}, "status", "conditions")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, sb)).To(Succeed())
	}
	// resumedPod plays agent-sandbox and GKE after a resume: the Sandbox is no longer
	// Suspended and its new pod is Ready, restored or not.
	resumedPod := func(h harnessState, restored bool) {
		sb := &unstructured.Unstructured{}
		sb.SetGroupVersionKind(sandbox.SandboxGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.ma.Namespace, Name: h.sandbox}, sb)).To(Succeed())
		Expect(unstructured.SetNestedSlice(sb.Object, []any{}, "status", "conditions")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, sb)).To(Succeed())
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: h.sandbox, Namespace: h.ma.Namespace},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "harness", Image: testHarnessEchoImage}}}}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pod) })
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		if restored {
			pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{Type: sandbox.PodRestoredCondition, Status: corev1.ConditionTrue})
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	It("checkpoints the idle sandbox, suspends it once the snapshot is Ready, and reports the restore on resume", func() {
		h := ready("lane-gcs")

		By("the sandbox's pods carry the label the namespace's policy selects")
		template := &unstructured.Unstructured{}
		template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.ma.Namespace, Name: sandbox.TemplateName(h.ma)}, template)).To(Succeed())
		labels, _, _ := unstructured.NestedStringMap(template.Object, "spec", "podTemplate", "metadata", "labels")
		Expect(labels).To(HaveKeyWithValue(sandbox.SnapshotLabel, "true"))

		By("past the deadline: the policy is applied, a trigger targets the pod, and the sandbox keeps serving")
		*h.clock = h.created.Add(2 * time.Minute)
		outcome, err := h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Status).To(Equal(metav1.ConditionTrue))
		Expect(outcome.Reason).To(Equal(reasonSandboxSnapshotting))
		Expect(mode(h)).To(Equal(sandbox.OperatingModeRunning))
		policy := &unstructured.Unstructured{}
		policy.SetGroupVersionKind(sandbox.PodSnapshotPolicyGVK)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.ma.Namespace, Name: sandbox.PodSnapshotPolicyName}, policy)).To(Succeed())
		storage, _, _ := unstructured.NestedString(policy.Object, "spec", "storageConfigName")
		Expect(storage).To(Equal("lane-gcs"))
		group, _, _ := unstructured.NestedStringSlice(policy.Object, "spec", "snapshotGroupingRules", "groupByLabelValue", "labels")
		Expect(group).To(ConsistOf(sandbox.SandboxNameHashLabel), "each sandbox restores only its own memory")
		t := trigger(h)
		Expect(t).NotTo(BeNil())
		target, _, _ := unstructured.NestedString(t.Object, "spec", "targetPod")
		Expect(target).To(Equal(h.sandbox))
		Expect(t.GetOwnerReferences()).To(ContainElement(HaveField("UID", h.ma.UID)))

		By("still checkpointing on the next pass: one trigger, no suspension")
		_, err = h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(mode(h)).To(Equal(sandbox.OperatingModeRunning))
		Expect(trigger(h).GetName()).To(Equal(t.GetName()))

		By("the snapshot is Ready: suspended")
		snapshot(h, t, "snap-"+h.ma.Name)
		outcome, err = h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonSandboxSuspended))
		Expect(mode(h)).To(Equal(sandbox.OperatingModeSuspended))
		Expect(memory(h).Reason).To(Equal(reasonMemorySnapshotted))

		By("a request wakes it; GKE restores the new pod from the snapshot")
		suspendedAt := h.clock.Add(5 * time.Second)
		suspendSettles(h, suspendedAt)
		wake := suspendedAt.Add(time.Minute)
		h.ma.Annotations = map[string]string{platformv1beta1.AnnotationLastActivity: wake.UTC().Format(time.RFC3339)}
		*h.clock = wake.Add(time.Second)
		outcome, err = h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonSandboxResuming))
		resumedPod(h, true)
		outcome, err = h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("SandboxClaimReady"))
		Expect(memory(h).Status).To(Equal(metav1.ConditionTrue))
		Expect(memory(h).Reason).To(Equal(reasonMemoryRestored))

		By("deleting the agent deletes its memory images (GKE admits no owner reference on a PodSnapshot)")
		Expect(h.r.Teardown(ctx, h.ma)).To(Succeed())
		Eventually(func() bool {
			ps := &unstructured.Unstructured{}
			ps.SetGroupVersionKind(sandbox.PodSnapshotGVK)
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.ma.Namespace, Name: "snap-" + h.ma.Name}, ps))
		}).Should(BeTrue())
	})

	It("drops the agent's snapshots when its template changes, so the new configuration is not restored away", func() {
		h := ready("lane-gcs")
		*h.clock = h.created.Add(2 * time.Minute)
		_, err := h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		snapshot(h, trigger(h), "snap-"+h.ma.Name)
		_, err = h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(mode(h)).To(Equal(sandbox.OperatingModeSuspended))

		h.ma.Spec.Tools = []platformv1beta1.ToolSpec{{Name: "search", Kind: "Service", URL: "http://search.default.svc:9090"}}
		Expect(k8sClient.Update(ctx, h.ma)).To(Succeed())
		outcome, err := h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("SandboxRecreating"))
		Eventually(func() bool {
			ps := &unstructured.Unstructured{}
			ps.SetGroupVersionKind(sandbox.PodSnapshotGVK)
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.ma.Namespace, Name: "snap-" + h.ma.Name}, ps))
		}).Should(BeTrue(), "GKE's restore ignores the environment the new template carries")
	})

	It("reports a cold start when GKE found no matching snapshot", func() {
		h := ready("lane-gcs")
		*h.clock = h.created.Add(2 * time.Minute)
		_, err := h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		snapshot(h, trigger(h), "snap-"+h.ma.Name)
		_, err = h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		suspendedAt := h.clock.Add(5 * time.Second)
		suspendSettles(h, suspendedAt)
		h.ma.Annotations = map[string]string{platformv1beta1.AnnotationLastActivity: suspendedAt.Add(time.Minute).UTC().Format(time.RFC3339)}
		*h.clock = suspendedAt.Add(61 * time.Second)
		_, err = h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		resumedPod(h, false)
		_, err = h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(memory(h).Status).To(Equal(metav1.ConditionFalse))
		Expect(memory(h).Reason).To(Equal(reasonMemoryColdStarted))
	})

	It("drops a checkpoint a request interrupts, and snapshots the next idle period afresh", func() {
		h := ready("lane-gcs")
		*h.clock = h.created.Add(2 * time.Minute)
		_, err := h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		first := trigger(h).GetName()

		By("a request mid-checkpoint: the deadline moves on and the sandbox stays up")
		busy := h.clock.Add(10 * time.Second)
		h.ma.Annotations = map[string]string{platformv1beta1.AnnotationLastActivity: busy.UTC().Format(time.RFC3339)}
		*h.clock = busy.Add(time.Second)
		outcome, err := h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal("SandboxClaimReady"))
		Expect(mode(h)).To(Equal(sandbox.OperatingModeRunning))

		By("idle again: a new trigger for the new period")
		*h.clock = busy.Add(2 * time.Minute)
		_, err = h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(trigger(h).GetName()).NotTo(Equal(first))
	})

	It("suspends without memory after a checkpoint times out, deleting older snapshots so it cannot wake stale", func() {
		h := ready("lane-gcs")
		By("an earlier pause left a snapshot")
		*h.clock = h.created.Add(2 * time.Minute)
		_, err := h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		old := trigger(h)
		snapshot(h, old, "old-"+h.ma.Name)

		By("a later idle period whose checkpoint never completes")
		// A trigger's age is judged by its creation timestamp, which the API server sets from
		// the real clock: the later period is anchored to it.
		later := time.Now().Add(time.Minute)
		h.ma.Annotations = map[string]string{platformv1beta1.AnnotationLastActivity: later.UTC().Format(time.RFC3339)}
		*h.clock = later.Add(2 * time.Minute)
		outcome, err := h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonSandboxSnapshotting))
		Expect(trigger(h).GetName()).NotTo(Equal(old.GetName()))
		*h.clock = later.Add(2*time.Minute + snapshotTimeout + time.Minute)
		outcome, err = h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonSandboxSuspended))
		Expect(mode(h)).To(Equal(sandbox.OperatingModeSuspended))
		Expect(memory(h).Reason).To(Equal(reasonMemoryFailed))
		Eventually(func() bool {
			ps := &unstructured.Unstructured{}
			ps.SetGroupVersionKind(sandbox.PodSnapshotGVK)
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: h.ma.Namespace, Name: "old-" + h.ma.Name}, ps))
		}).Should(BeTrue(), "the stale snapshot is deleted")
	})

	It("suspends a Kata sandbox like hibernation=Suspend, and says so: Pod Snapshots checkpoint gVisor only", func() {
		rc := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "kata"}, Handler: "kata-qemu-runtime-rs"}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, rc))).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })
		h := ready("gs://snapshots", "kata")
		*h.clock = h.created.Add(2 * time.Minute)
		outcome, err := h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonSandboxSuspended))
		Expect(memory(h).Reason).To(Equal(reasonMemoryUnavailable))
		Expect(memory(h).Message).To(ContainSubstring("runs under Kata (RuntimeClass kata)"))
		Expect(trigger(h)).To(BeNil(), "no checkpoint is asked of a Kata pod")
	})

	It("suspends like hibernation=Suspend, and says so, where there are no Pod Snapshots", func() {
		h := ready("")
		*h.clock = h.created.Add(2 * time.Minute)
		outcome, err := h.r.Reconcile(ctx, h.ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Reason).To(Equal(reasonSandboxSuspended))
		Expect(mode(h)).To(Equal(sandbox.OperatingModeSuspended))
		Expect(memory(h).Status).To(Equal(metav1.ConditionFalse))
		Expect(memory(h).Reason).To(Equal(reasonMemoryUnavailable))
		Expect(trigger(h)).To(BeNil())
	})
})
