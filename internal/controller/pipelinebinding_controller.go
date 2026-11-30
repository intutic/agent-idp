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
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/argoevents"
	"github.com/intutic/agent-idp/pkg/pipelinerunner"
	argopipeline "github.com/intutic/agent-idp/pkg/pipelinerunner/argo"
)

// PipelineBinding condition taxonomy, local to this controller like ToolBinding's.
const (
	// conditionPipelineBindingTemplatesResolved: every WorkflowTemplate the binding names exists.
	conditionPipelineBindingTemplatesResolved = "TemplatesResolved"
	// conditionPipelineBindingEventsReady: the EventSource and Sensor are applied and the
	// sensor account may create runs in this namespace (trigger argo-events).
	conditionPipelineBindingEventsReady = "EventsReady"
	// conditionPipelineBindingOnboardingSubmitted: the one-shot onboarding run went out.
	conditionPipelineBindingOnboardingSubmitted = "OnboardingSubmitted"

	ownerKindPipelineBinding = "PipelineBinding"
	// pipelineBindingRequeueInterval re-checks templates and re-lists bound agents.
	pipelineBindingRequeueInterval = time.Minute
	// DefaultSensorServiceAccount is the chart's sensor ServiceAccount in the pipelines namespace.
	DefaultSensorServiceAccount = "agentidp-sensor"
)

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=pipelinebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=pipelinebindings/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=pipelinebindings/finalizers,verbs=update
// +kubebuilder:rbac:groups=argoproj.io,resources=eventsources;sensors,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=argoproj.io,resources=clusterworkflowtemplates;workflowtemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=evalruns,verbs=create

// PipelineBindingReconciler gives PipelineBinding a controller (row 6, M19b). Until
// 2026-09-25 the kind had none: spec.trigger's "argo-events" value was reserved and
// ManagedAgent.spec.pipelineBindingRef was read by nothing.
//
//   - trigger reconciler: the named (Cluster)WorkflowTemplates must exist
//     (TemplatesResolved); when workflowTemplates.onboarding is named, one onboarding run is
//     submitted once per binding (parameters: the binding, its bound agents) and recorded on
//     status.onboardingRun.
//   - trigger argo-events: an EventSource (calendar or webhook) and a Sensor are applied in
//     the pipelines namespace, next to the chart's EventBus; the Sensor's Kubernetes trigger
//     creates an AgentWorkflow per event in the binding's namespace from the target
//     AgentWorkflow's spec, and a Role + RoleBinding here let the chart's sensor ServiceAccount
//     do exactly that. The objects in the other namespace cannot carry an owner reference, so
//     a finalizer removes them.
//
// Either way status.boundAgents lists the ManagedAgents whose spec.pipelineBindingRef names
// the binding (admission refuses a dangling one); agents are watched so the list follows them.
type PipelineBindingReconciler struct {
	client.Client
	Scheme  *runtime.Scheme
	Applier *Applier
	// Runner submits the onboarding run; nil disables that (envtest without Argo).
	Runner pipelinerunner.Runner
	// PipelinesNamespace is where Argo Workflows, the EventBus, EventSources and Sensors live.
	PipelinesNamespace string
	// SensorServiceAccount is the chart's sensor ServiceAccount in PipelinesNamespace.
	SensorServiceAccount string
}

func (r *PipelineBindingReconciler) pipelinesNamespace() string {
	if r.PipelinesNamespace != "" {
		return r.PipelinesNamespace
	}
	return argopipeline.DefaultNamespace
}

func (r *PipelineBindingReconciler) sensorServiceAccount() string {
	if r.SensorServiceAccount != "" {
		return r.SensorServiceAccount
	}
	return DefaultSensorServiceAccount
}

// Reconcile is the PipelineBinding loop.
func (r *PipelineBindingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	pb := &platformv1beta1.PipelineBinding{}
	if err := r.Get(ctx, req.NamespacedName, pb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !pb.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, pb)
	}
	if !controllerutil.ContainsFinalizer(pb, platformv1beta1.Finalizer) {
		controllerutil.AddFinalizer(pb, platformv1beta1.Finalizer)
		if err := r.Update(ctx, pb); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		return ctrl.Result{Requeue: true}, nil
	}

	agents, err := r.boundAgents(ctx, pb)
	if err != nil {
		return ctrl.Result{}, err
	}
	pb.Status.BoundAgents = agents

	if pb.Spec.Trigger == "argo-events" {
		if err := r.reconcileEvents(ctx, pb); err != nil {
			return ctrl.Result{}, err
		}
	} else {
		r.reconcileTemplates(ctx, pb)
		r.reconcileOnboarding(ctx, pb)
		pb.Status.EventSource, pb.Status.Sensor, pb.Status.WebhookURL = "", "", ""
	}
	if err := r.reconcileEvalOnChange(ctx, pb); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Status().Update(ctx, pb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{RequeueAfter: pipelineBindingRequeueInterval}, nil
}

// boundAgents lists (sorted) the ManagedAgents in the namespace naming this binding — a
// namespace list filtered here rather than a field index: a namespace holds a handful of
// agents, and the binding requeues every minute anyway.
func (r *PipelineBindingReconciler) boundAgents(ctx context.Context, pb *platformv1beta1.PipelineBinding) ([]string, error) {
	var list platformv1beta1.ManagedAgentList
	if err := r.List(ctx, &list, client.InNamespace(pb.Namespace)); err != nil {
		return nil, fmt.Errorf("listing ManagedAgents in %s: %w", pb.Namespace, err)
	}
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		if list.Items[i].Spec.PipelineBindingRef == pb.Name {
			names = append(names, list.Items[i].Name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// reconcileTemplates checks every named WorkflowTemplate exists — a ClusterWorkflowTemplate,
// or a WorkflowTemplate in the pipelines namespace.
func (r *PipelineBindingReconciler) reconcileTemplates(ctx context.Context, pb *platformv1beta1.PipelineBinding) {
	var missing []string
	for _, name := range []string{pb.Spec.WorkflowTemplates.Onboarding, pb.Spec.WorkflowTemplates.Finetune, pb.Spec.WorkflowTemplates.Eval} {
		if name == "" {
			continue
		}
		cluster := &unstructured.Unstructured{}
		cluster.SetGroupVersionKind(argopipeline.ClusterWorkflowTemplateGVK)
		if err := r.Get(ctx, client.ObjectKey{Name: name}, cluster); err == nil {
			continue
		}
		namespaced := &unstructured.Unstructured{}
		namespaced.SetGroupVersionKind(argopipeline.WorkflowTemplateGVK)
		if err := r.Get(ctx, client.ObjectKey{Namespace: r.pipelinesNamespace(), Name: name}, namespaced); err == nil {
			continue
		}
		missing = append(missing, name)
	}
	if len(missing) > 0 {
		setCondition(&pb.Status.Conditions, pb.Generation, conditionPipelineBindingTemplatesResolved, metav1.ConditionFalse, "TemplateNotFound",
			"no ClusterWorkflowTemplate or WorkflowTemplate in "+r.pipelinesNamespace()+" named: "+strings.Join(missing, ", "))
		return
	}
	setCondition(&pb.Status.Conditions, pb.Generation, conditionPipelineBindingTemplatesResolved, metav1.ConditionTrue, "TemplatesResolved", "")
}

// reconcileOnboarding submits workflowTemplates.onboarding once per binding, when named,
// with the binding and its bound agents as parameters, and records the run.
func (r *PipelineBindingReconciler) reconcileOnboarding(ctx context.Context, pb *platformv1beta1.PipelineBinding) {
	template := pb.Spec.WorkflowTemplates.Onboarding
	switch {
	case template == "":
		setCondition(&pb.Status.Conditions, pb.Generation, conditionPipelineBindingOnboardingSubmitted, metav1.ConditionTrue, "NoOnboardingTemplate", "")
		return
	case pb.Status.OnboardingRun != "":
		setCondition(&pb.Status.Conditions, pb.Generation, conditionPipelineBindingOnboardingSubmitted, metav1.ConditionTrue, "Submitted", "run "+pb.Status.OnboardingRun)
		return
	case r.Runner == nil:
		setCondition(&pb.Status.Conditions, pb.Generation, conditionPipelineBindingOnboardingSubmitted, metav1.ConditionFalse, "RunnerUnavailable", "no pipeline runner configured")
		return
	case !conditionTrue(pb.Status.Conditions, conditionPipelineBindingTemplatesResolved):
		setCondition(&pb.Status.Conditions, pb.Generation, conditionPipelineBindingOnboardingSubmitted, metav1.ConditionFalse, "TemplateNotFound", "waiting for the onboarding template")
		return
	}
	owner := pipelinerunner.OwnerRef{Kind: ownerKindPipelineBinding, Namespace: pb.Namespace, Name: pb.Name, UID: string(pb.UID)}
	if ref, found, err := r.Runner.FindByOwner(ctx, owner); err == nil && found {
		pb.Status.OnboardingRun = ref.Name
		setCondition(&pb.Status.Conditions, pb.Generation, conditionPipelineBindingOnboardingSubmitted, metav1.ConditionTrue, "Submitted", "run "+ref.Name)
		return
	}
	params := map[string]string{"pipeline-binding": pb.Namespace + "/" + pb.Name, "bound-agents": strings.Join(pb.Status.BoundAgents, ",")}
	ref, err := r.Runner.Submit(ctx, template, params, owner, pipelinerunner.SubmitOptions{})
	if err != nil {
		setCondition(&pb.Status.Conditions, pb.Generation, conditionPipelineBindingOnboardingSubmitted, metav1.ConditionFalse, "SubmitFailed", err.Error())
		return
	}
	pb.Status.OnboardingRun = ref.Name
	setCondition(&pb.Status.Conditions, pb.Generation, conditionPipelineBindingOnboardingSubmitted, metav1.ConditionTrue, "Submitted", "run "+ref.Name)
}

// reconcileEvents applies the Role/RoleBinding here and the EventSource + Sensor in the
// pipelines namespace for trigger argo-events.
func (r *PipelineBindingReconciler) reconcileEvents(ctx context.Context, pb *platformv1beta1.PipelineBinding) error {
	if pb.Spec.Events == nil {
		setCondition(&pb.Status.Conditions, pb.Generation, conditionPipelineBindingEventsReady, metav1.ConditionFalse, "EventsMissing", "spec.events is required with trigger argo-events")
		return nil
	}
	target := &platformv1beta1.AgentWorkflow{}
	if pb.Spec.Events.Target.Eval {
		target = nil
	} else if err := r.Get(ctx, client.ObjectKey{Namespace: pb.Namespace, Name: pb.Spec.Events.Target.WorkflowRef}, target); err != nil {
		if apierrors.IsNotFound(err) {
			setCondition(&pb.Status.Conditions, pb.Generation, conditionPipelineBindingEventsReady, metav1.ConditionFalse, "TargetWorkflowNotFound",
				fmt.Sprintf("AgentWorkflow %q not found in %s", pb.Spec.Events.Target.WorkflowRef, pb.Namespace))
			return nil
		}
		return fmt.Errorf("reading target AgentWorkflow: %w", err)
	}

	role, binding := argoevents.BuildSensorRole(pb, r.pipelinesNamespace(), r.sensorServiceAccount())
	if err := r.Applier.Apply(ctx, role, pb); err != nil {
		return fmt.Errorf("applying sensor Role: %w", err)
	}
	if err := r.Applier.Apply(ctx, binding, pb); err != nil {
		return fmt.Errorf("applying sensor RoleBinding: %w", err)
	}
	source, err := argoevents.BuildEventSource(pb, r.pipelinesNamespace())
	if err != nil {
		return err
	}
	if err := r.Applier.Apply(ctx, source, nil); err != nil {
		return fmt.Errorf("applying EventSource: %w", err)
	}
	var sensor *unstructured.Unstructured
	runs := "EvalRun of the binding's eval"
	if target == nil {
		sensor, err = argoevents.BuildEvalSensor(pb, r.pipelinesNamespace(), r.sensorServiceAccount())
	} else {
		sensor, err = argoevents.BuildSensor(pb, target, r.pipelinesNamespace(), r.sensorServiceAccount())
		runs = "AgentWorkflow " + target.Name
	}
	if err != nil {
		return err
	}
	if err := r.Applier.Apply(ctx, sensor, nil); err != nil {
		return fmt.Errorf("applying Sensor: %w", err)
	}
	pb.Status.EventSource, pb.Status.Sensor = source.GetName(), sensor.GetName()
	pb.Status.WebhookURL = ""
	if pb.Spec.Events.Webhook != nil {
		pb.Status.WebhookURL = argoevents.WebhookURL(pb, r.pipelinesNamespace())
	}
	setCondition(&pb.Status.Conditions, pb.Generation, conditionPipelineBindingEventsReady, metav1.ConditionTrue, "EventsApplied",
		fmt.Sprintf("EventSource and Sensor %s in %s start an %s per event", source.GetName(), r.pipelinesNamespace(), runs))
	// The trigger runs a snapshot of the target; the templates condition is about the
	// reconciler path and reads True here so the aggregate is honest.
	setCondition(&pb.Status.Conditions, pb.Generation, conditionPipelineBindingTemplatesResolved, metav1.ConditionTrue, "EventDriven", "")
	setCondition(&pb.Status.Conditions, pb.Generation, conditionPipelineBindingOnboardingSubmitted, metav1.ConditionTrue, "EventDriven", "")
	return nil
}

// reconcileEvalOnChange starts an EvalRun when spec.eval.agent.runOnChange is set and the
// agent, Ready, has a generation no run was started for. The generation is recorded in the
// binding's status in the same update that follows, so a failed status write repeats at most
// one run.
func (r *PipelineBindingReconciler) reconcileEvalOnChange(ctx context.Context, pb *platformv1beta1.PipelineBinding) error {
	ev := pb.Spec.Eval
	if ev == nil || ev.Agent == nil || !ev.Agent.RunOnChange {
		return nil
	}
	agent := &platformv1beta1.ManagedAgent{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: pb.Namespace, Name: ev.Agent.Name}, agent); err != nil {
		return client.IgnoreNotFound(err)
	}
	if agent.Generation == pb.Status.EvalAgentGeneration || !conditionTrue(agent.Status.Conditions, platformv1beta1.ConditionReady) {
		return nil
	}
	run := &platformv1beta1.EvalRun{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: pb.Name + "-",
			Namespace:    pb.Namespace,
			Labels:       map[string]string{argoevents.LabelBinding: pb.Namespace + "." + pb.Name},
		},
		Spec: platformv1beta1.EvalRunSpec{PipelineBindingRef: pb.Name},
	}
	if err := r.Create(ctx, run); err != nil {
		return fmt.Errorf("creating EvalRun for %s generation %d: %w", agent.Name, agent.Generation, err)
	}
	logf.FromContext(ctx).Info("Created EvalRun for a changed agent", "evalRun", run.Name, "agent", agent.Name, "generation", agent.Generation)
	pb.Status.EvalAgentGeneration, pb.Status.LastEvalRun = agent.Generation, run.Name
	return nil
}

// reconcileDelete removes the objects in the pipelines namespace (no owner reference can
// reach across namespaces) and releases the finalizer; the Role/RoleBinding here are GC'd.
func (r *PipelineBindingReconciler) reconcileDelete(ctx context.Context, pb *platformv1beta1.PipelineBinding) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(pb, platformv1beta1.Finalizer) {
		return ctrl.Result{}, nil
	}
	for _, kind := range []string{"EventSource", "Sensor"} {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(argoevents.EventSourceGVK)
		if kind == "Sensor" {
			u.SetGroupVersionKind(argoevents.SensorGVK)
		}
		u.SetName(argoevents.ObjectName(pb))
		u.SetNamespace(r.pipelinesNamespace())
		if err := r.Delete(ctx, u); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return ctrl.Result{}, fmt.Errorf("deleting %s %s: %w", kind, u.GetName(), err)
		}
	}
	controllerutil.RemoveFinalizer(pb, platformv1beta1.Finalizer)
	if err := r.Update(ctx, pb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{}, nil
}

// SetupWithManager registers the controller: the binding itself, the agents that name it
// (status.boundAgents) and the AgentWorkflows event-driven bindings snapshot.
func (r *PipelineBindingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.PipelineBinding{}).
		Named("pipelinebinding").
		Watches(&platformv1beta1.ManagedAgent{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			ma, ok := obj.(*platformv1beta1.ManagedAgent)
			if !ok {
				return nil
			}
			out := r.bindingsEvaluating(ctx, ma)
			if ma.Spec.PipelineBindingRef != "" {
				out = append(out, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: ma.Namespace, Name: ma.Spec.PipelineBindingRef}})
			}
			return out
		})).
		Watches(&platformv1beta1.AgentWorkflow{}, handler.EnqueueRequestsFromMapFunc(r.bindingsTargeting)).
		Complete(r)
}

// bindingsTargeting maps an AgentWorkflow to the event-driven bindings in its namespace whose
// target it is, so a changed target re-renders the Sensor's snapshot.
func (r *PipelineBindingReconciler) bindingsTargeting(ctx context.Context, obj client.Object) []reconcile.Request {
	var list platformv1beta1.PipelineBindingList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range list.Items {
		pb := &list.Items[i]
		if pb.Spec.Events != nil && pb.Spec.Events.Target.WorkflowRef == obj.GetName() {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(pb)})
		}
	}
	return out
}

// bindingsEvaluating maps a ManagedAgent to the bindings in its namespace that evaluate it on
// change, so a new generation starts a run without waiting for the requeue.
func (r *PipelineBindingReconciler) bindingsEvaluating(ctx context.Context, ma *platformv1beta1.ManagedAgent) []reconcile.Request {
	var list platformv1beta1.PipelineBindingList
	if err := r.List(ctx, &list, client.InNamespace(ma.Namespace)); err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range list.Items {
		if ev := list.Items[i].Spec.Eval; ev != nil && ev.Agent != nil && ev.Agent.RunOnChange && ev.Agent.Name == ma.Name {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
	}
	return out
}
