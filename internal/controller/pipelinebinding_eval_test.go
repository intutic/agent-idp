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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/argoevents"
)

// A PipelineBinding's evaluation (spec.eval): an event starts an EvalRun through the Sensor, and
// a changed agent starts one through the controller.
var _ = Describe("PipelineBindingReconciler evaluations", func() {
	const pipelinesNS = "pb-pipelines"
	eval := func(agent string, onChange bool) *platformv1beta1.PipelineBindingEval {
		ev := &platformv1beta1.PipelineBindingEval{SandboxServiceRef: "evals", ServiceAccountName: "harbor", Args: []string{"-d", "terminal-bench@2.0"}}
		if agent != "" {
			ev.Agent = &platformv1beta1.PipelineBindingEvalAgent{Name: agent, RunOnChange: onChange}
		}
		return ev
	}
	reconcileBinding := func(key types.NamespacedName) *platformv1beta1.PipelineBinding {
		r := &PipelineBindingReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			PipelinesNamespace: pipelinesNS, SensorServiceAccount: "sensor-sa"}
		for range 2 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
		got := &platformv1beta1.PipelineBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		return got
	}
	runsOf := func(pb *platformv1beta1.PipelineBinding) []platformv1beta1.EvalRun {
		var list platformv1beta1.EvalRunList
		Expect(k8sClient.List(ctx, &list, client.InNamespace(pb.Namespace), client.MatchingLabels{argoevents.LabelBinding: pb.Namespace + "." + pb.Name})).To(Succeed())
		return list.Items
	}

	BeforeEach(func() {
		ns := &unstructured.Unstructured{}
		ns.SetAPIVersion("v1")
		ns.SetKind("Namespace")
		ns.SetName(pipelinesNS)
		if err := k8sClient.Create(ctx, ns); err != nil {
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue())
		}
	})

	It("renders a Sensor that creates an EvalRun per event, and a Role for exactly that", func() {
		name := "pb-eval-events-" + randSuffix()
		pb := &platformv1beta1.PipelineBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: platformv1beta1.PipelineBindingSpec{
				Trigger: "argo-events",
				Events: &platformv1beta1.PipelineBindingEvents{
					Calendar: &platformv1beta1.PipelineBindingCalendarEvent{Schedule: "0 3 * * *"},
					Target:   platformv1beta1.PipelineBindingEventTarget{Eval: true},
				},
				Eval: eval("", false),
			},
		}
		Expect(k8sClient.Create(ctx, pb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pb) })
		got := reconcileBinding(types.NamespacedName{Namespace: "default", Name: name})
		Expect(conditionTrue(got.Status.Conditions, conditionPipelineBindingEventsReady)).To(BeTrue())

		sensor := &unstructured.Unstructured{}
		sensor.SetGroupVersionKind(argoevents.SensorGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: pipelinesNS, Name: got.Status.Sensor}, sensor)).To(Succeed())
		triggers, _, _ := unstructured.NestedSlice(sensor.Object, "spec", "triggers")
		k8sTrigger := triggers[0].(map[string]any)["template"].(map[string]any)["k8s"].(map[string]any)
		Expect(k8sTrigger).NotTo(HaveKey("parameters"))
		resource := k8sTrigger["source"].(map[string]any)["resource"].(map[string]any)
		Expect(resource["kind"]).To(Equal("EvalRun"))
		Expect(resource["spec"]).To(Equal(map[string]any{"pipelineBindingRef": name}))
		Expect(resource["metadata"].(map[string]any)["labels"]).To(HaveKeyWithValue(argoevents.LabelBinding, "default."+name))

		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: argoevents.RoleName(pb)}, role)).To(Succeed())
		Expect(role.Rules[0].Resources).To(Equal([]string{"evalruns"}))
		Expect(role.Rules[0].Verbs).To(Equal([]string{"create"}))
	})

	It("starts one EvalRun per Ready generation of an agent evaluated on change", func() {
		suffix := randSuffix()
		agent := newTestManagedAgent("eval-change-" + suffix)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, agent) })
		pb := &platformv1beta1.PipelineBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "pb-eval-change-" + suffix, Namespace: "default"},
			Spec:       platformv1beta1.PipelineBindingSpec{Eval: eval(agent.Name, true)},
		}
		Expect(k8sClient.Create(ctx, pb)).To(Succeed())
		DeferCleanup(func() {
			for _, r := range runsOf(pb) {
				_ = k8sClient.Delete(ctx, &r)
			}
			_ = k8sClient.Delete(ctx, pb)
		})
		key := client.ObjectKeyFromObject(pb)

		By("waiting until the agent is Ready")
		Expect(reconcileBinding(key).Status.LastEvalRun).To(BeEmpty())
		Expect(runsOf(pb)).To(BeEmpty())

		setReady := func() {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(agent), agent)).To(Succeed())
			agent.Status.Conditions = []metav1.Condition{{Type: platformv1beta1.ConditionReady, Status: metav1.ConditionTrue, Reason: "Ready",
				LastTransitionTime: metav1.Now(), ObservedGeneration: agent.Generation}}
			Expect(k8sClient.Status().Update(ctx, agent)).To(Succeed())
		}
		setReady()
		got := reconcileBinding(key)
		Expect(got.Status.EvalAgentGeneration).To(Equal(agent.Generation))
		Expect(runsOf(pb)).To(HaveLen(1), "one run for the generation, though the binding reconciled twice")
		Expect(runsOf(pb)[0].Name).To(Equal(got.Status.LastEvalRun))

		By("starting another when the agent's spec changes")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(agent), agent)).To(Succeed())
		agent.Spec.Model.Model = "claude-opus"
		Expect(k8sClient.Update(ctx, agent)).To(Succeed())
		setReady()
		Expect(reconcileBinding(key).Status.EvalAgentGeneration).To(Equal(agent.Generation))
		Expect(runsOf(pb)).To(HaveLen(2))
	})

	It("refuses an eval target without spec.eval, and a target naming both (CEL)", func() {
		pb := &platformv1beta1.PipelineBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "pb-eval-cel-" + randSuffix(), Namespace: "default"},
			Spec: platformv1beta1.PipelineBindingSpec{
				Trigger: "argo-events",
				Events: &platformv1beta1.PipelineBindingEvents{
					Calendar: &platformv1beta1.PipelineBindingCalendarEvent{Schedule: "0 3 * * *"},
					Target:   platformv1beta1.PipelineBindingEventTarget{Eval: true},
				},
			},
		}
		Expect(k8sClient.Create(ctx, pb)).To(MatchError(ContainSubstring("events.target.eval needs spec.eval")))
		pb.Spec.Eval = eval("", false)
		pb.Spec.Events.Target.WorkflowRef = "wf"
		Expect(k8sClient.Create(ctx, pb)).To(MatchError(ContainSubstring("exactly one of target.workflowRef or target.eval")))
		pb.Spec.Events.Target = platformv1beta1.PipelineBindingEventTarget{}
		Expect(k8sClient.Create(ctx, pb)).To(MatchError(ContainSubstring("exactly one of target.workflowRef or target.eval")))
	})
})
