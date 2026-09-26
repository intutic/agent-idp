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
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/argoevents"
	"github.com/intutic/agent-idp/pkg/pipelinerunner"
	argopipeline "github.com/intutic/agent-idp/pkg/pipelinerunner/argo"
)

// PipelineBindingReconciler (row 6, M19b) against the vendored Argo Workflows and Argo Events
// CRDs: the templates gate and one-shot onboarding run for trigger reconciler, the
// EventSource/Sensor/Role rendering and finalizer cleanup for trigger argo-events. Argo's
// controllers are absent here, so nothing consumes the objects — the live M19b suite does that.
var _ = Describe("PipelineBindingReconciler", func() {
	const pipelinesNS = "pb-pipelines"

	newReconciler := func(runner pipelinerunner.Runner) *PipelineBindingReconciler {
		return &PipelineBindingReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(), Applier: NewApplier(k8sClient, k8sClient.Scheme()),
			Runner: runner, PipelinesNamespace: pipelinesNS, SensorServiceAccount: "sensor-sa",
		}
	}
	reconcileTwice := func(r *PipelineBindingReconciler, key types.NamespacedName) *platformv1beta1.PipelineBinding {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		got := &platformv1beta1.PipelineBinding{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		return got
	}
	condition := func(pb *platformv1beta1.PipelineBinding, t string) *metav1.Condition {
		for i := range pb.Status.Conditions {
			if pb.Status.Conditions[i].Type == t {
				return &pb.Status.Conditions[i]
			}
		}
		return nil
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

	It("resolves templates, lists bound agents and submits the onboarding run exactly once (trigger reconciler)", func() {
		suffix := randSuffix()
		name := "pb-reconciler-" + suffix
		templateName := "onboard-" + suffix
		runner := newFakePipelineRunner()

		pb := &platformv1beta1.PipelineBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: platformv1beta1.PipelineBindingSpec{
				Trigger:           "reconciler",
				WorkflowTemplates: platformv1beta1.PipelineBindingWorkflowTemplates{Onboarding: templateName},
			},
		}
		Expect(k8sClient.Create(ctx, pb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pb) })
		key := types.NamespacedName{Namespace: "default", Name: name}

		agent := newTestManagedAgent("pb-agent-" + suffix)
		agent.Spec.PipelineBindingRef = name
		Expect(k8sClient.Update(ctx, agent)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, agent) })

		By("reporting the missing template and holding the onboarding run")
		got := reconcileTwice(newReconciler(runner), key)
		Expect(got.Finalizers).To(ContainElement(platformv1beta1.Finalizer))
		Expect(got.Status.BoundAgents).To(Equal([]string{agent.Name}))
		Expect(condition(got, conditionPipelineBindingTemplatesResolved).Reason).To(Equal("TemplateNotFound"))
		Expect(condition(got, conditionPipelineBindingOnboardingSubmitted).Status).To(Equal(metav1.ConditionFalse))
		Expect(got.Status.OnboardingRun).To(BeEmpty())

		By("submitting once the ClusterWorkflowTemplate exists")
		cwt := &unstructured.Unstructured{}
		cwt.SetGroupVersionKind(argopipeline.ClusterWorkflowTemplateGVK)
		cwt.SetName(templateName)
		Expect(unstructured.SetNestedField(cwt.Object, "main", "spec", "entrypoint")).To(Succeed())
		Expect(k8sClient.Create(ctx, cwt)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cwt) })

		got = reconcileTwice(newReconciler(runner), key)
		Expect(conditionTrue(got.Status.Conditions, conditionPipelineBindingTemplatesResolved)).To(BeTrue())
		Expect(conditionTrue(got.Status.Conditions, conditionPipelineBindingOnboardingSubmitted)).To(BeTrue())
		Expect(got.Status.OnboardingRun).NotTo(BeEmpty())
		owner := pipelinerunner.OwnerRef{Kind: ownerKindPipelineBinding, Namespace: "default", Name: name}
		Expect(runner.params[ownerKey(owner)]).To(HaveKeyWithValue("bound-agents", agent.Name))

		By("never submitting a second run")
		first := got.Status.OnboardingRun
		got = reconcileTwice(newReconciler(runner), key)
		Expect(got.Status.OnboardingRun).To(Equal(first))
		Expect(runner.runs).To(HaveLen(1))
	})

	It("renders the EventSource, Sensor and sensor Role for an event-driven binding and removes them on delete", func() {
		suffix := randSuffix()
		name := "pb-events-" + suffix
		target := &platformv1beta1.AgentWorkflow{
			ObjectMeta: metav1.ObjectMeta{Name: "target-" + suffix, Namespace: "default"},
			Spec: platformv1beta1.AgentWorkflowSpec{Steps: []platformv1beta1.AgentWorkflowStep{
				{Name: "run", AgentRef: "worker", Input: "placeholder"},
			}},
		}
		pb := &platformv1beta1.PipelineBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: platformv1beta1.PipelineBindingSpec{
				Trigger: "argo-events",
				Events: &platformv1beta1.PipelineBindingEvents{
					Webhook: &platformv1beta1.PipelineBindingWebhookEvent{Endpoint: "/hook", BodyKey: "prompt"},
					Target:  platformv1beta1.PipelineBindingEventTarget{WorkflowRef: target.Name},
				},
			},
		}
		Expect(k8sClient.Create(ctx, pb)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pb) })
		key := types.NamespacedName{Namespace: "default", Name: name}
		r := newReconciler(nil)

		By("waiting for the target AgentWorkflow")
		got := reconcileTwice(r, key)
		Expect(condition(got, conditionPipelineBindingEventsReady).Reason).To(Equal("TargetWorkflowNotFound"))

		Expect(k8sClient.Create(ctx, target)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, target) })
		got = reconcileTwice(r, key)
		Expect(conditionTrue(got.Status.Conditions, conditionPipelineBindingEventsReady)).To(BeTrue())
		Expect(got.Status.EventSource).To(Equal(argoevents.ObjectName(pb)))
		Expect(got.Status.Sensor).To(Equal(argoevents.ObjectName(pb)))
		Expect(got.Status.WebhookURL).To(Equal("http://" + argoevents.ObjectName(pb) + "-eventsource-svc." + pipelinesNS + ".svc.cluster.local:12000/hook"))

		By("checking the rendered objects")
		source := &unstructured.Unstructured{}
		source.SetGroupVersionKind(argoevents.EventSourceGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: pipelinesNS, Name: got.Status.EventSource}, source)).To(Succeed())
		endpoint, _, _ := unstructured.NestedString(source.Object, "spec", "webhook", "run", "endpoint")
		Expect(endpoint).To(Equal("/hook"))

		sensor := &unstructured.Unstructured{}
		sensor.SetGroupVersionKind(argoevents.SensorGVK)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: pipelinesNS, Name: got.Status.Sensor}, sensor)).To(Succeed())
		sa, _, _ := unstructured.NestedString(sensor.Object, "spec", "template", "serviceAccountName")
		Expect(sa).To(Equal("sensor-sa"))
		triggers, _, _ := unstructured.NestedSlice(sensor.Object, "spec", "triggers")
		Expect(triggers).To(HaveLen(1))
		k8sTrigger := triggers[0].(map[string]any)["template"].(map[string]any)["k8s"].(map[string]any)
		resource := k8sTrigger["source"].(map[string]any)["resource"].(map[string]any)
		Expect(resource["kind"]).To(Equal("AgentWorkflow"))
		Expect(resource["metadata"].(map[string]any)["generateName"]).To(Equal(name + "-"))
		Expect(resource["metadata"].(map[string]any)["namespace"]).To(Equal("default"))
		params := k8sTrigger["parameters"].([]any)
		Expect(params[0].(map[string]any)["src"].(map[string]any)["dataKey"]).To(Equal("body.prompt"))
		Expect(params[0].(map[string]any)["dest"]).To(Equal("spec.steps.0.input"))

		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: argoevents.RoleName(pb)}, role)).To(Succeed())
		Expect(role.Rules[0].Resources).To(Equal([]string{"agentworkflows"}))
		Expect(role.Rules[0].Verbs).To(Equal([]string{"create"}))
		Expect(role.OwnerReferences).To(HaveLen(1))
		binding := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: argoevents.RoleName(pb)}, binding)).To(Succeed())
		Expect(binding.Subjects[0].Namespace).To(Equal(pipelinesNS))
		Expect(binding.Subjects[0].Name).To(Equal("sensor-sa"))

		By("deleting the cross-namespace objects with the binding")
		Expect(k8sClient.Delete(ctx, pb)).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &platformv1beta1.PipelineBinding{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Namespace: pipelinesNS, Name: argoevents.ObjectName(pb)}, source))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Namespace: pipelinesNS, Name: argoevents.ObjectName(pb)}, sensor))).To(BeTrue())
	})

	It("refuses an events block without trigger argo-events, and the trigger without events (CEL)", func() {
		suffix := randSuffix()
		pb := &platformv1beta1.PipelineBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "pb-cel-" + suffix, Namespace: "default"},
			Spec: platformv1beta1.PipelineBindingSpec{
				Trigger: "reconciler",
				Events: &platformv1beta1.PipelineBindingEvents{
					Calendar: &platformv1beta1.PipelineBindingCalendarEvent{Schedule: "*/1 * * * *"},
					Target:   platformv1beta1.PipelineBindingEventTarget{WorkflowRef: "x"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, pb)).NotTo(Succeed())
		pb.Spec.Trigger = "argo-events"
		pb.Spec.Events = nil
		Expect(k8sClient.Create(ctx, pb)).NotTo(Succeed())
		pb.Spec.Events = &platformv1beta1.PipelineBindingEvents{
			Calendar: &platformv1beta1.PipelineBindingCalendarEvent{Schedule: "*/1 * * * *"},
			Webhook:  &platformv1beta1.PipelineBindingWebhookEvent{},
			Target:   platformv1beta1.PipelineBindingEventTarget{WorkflowRef: "x"},
		}
		Expect(k8sClient.Create(ctx, pb)).NotTo(Succeed(), "calendar and webhook are exclusive")
	})
})
