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

// Package argoevents renders the Argo Events objects a PipelineBinding with trigger
// argo-events needs (row 6, M19b): an EventSource (calendar or webhook) and a Sensor whose
// Kubernetes trigger creates one AgentWorkflow per event in the binding's namespace. Both
// live in the pipelines namespace next to the EventBus the chart renders there; the Sensor's
// pods run as the chart's sensor ServiceAccount, and the binding's controller grants that
// account "create agentworkflows" in the binding's namespace with a Role + RoleBinding built
// here too.
//
// Unstructured, like pkg/sandbox and pkg/kagent: Argo Events' CRDs are vendored with
// x-kubernetes-preserve-unknown-fields and the fields touched here are the documented ones
// (verified live on v1.9.11 — see hack/versions.env).
package argoevents

import (
	"fmt"
	"strconv"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// GVKs of the objects this package renders (argoproj.io/v1alpha1).
var (
	EventSourceGVK = schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "EventSource"}
	SensorGVK      = schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Sensor"}
	EventBusGVK    = schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "EventBus"}
)

// WebhookPort is the port every webhook EventSource listens on; the EventSource's Service
// exposes the same port.
const WebhookPort = 12000

// Names of the pieces a binding renders; deterministic so a re-render finds its own objects.
const (
	// LabelBinding marks every object rendered for a binding: "<namespace>.<name>".
	LabelBinding = "platform.agentidp.io/pipeline-binding"
	// LabelBindingNamespace is the binding's own namespace, for listing by namespace.
	LabelBindingNamespace = "platform.agentidp.io/pipeline-binding-namespace"
	// eventName is the one event each EventSource emits and the Sensor depends on.
	eventName = "run"
	// dependencyName is the Sensor dependency's name.
	dependencyName = "event"
	// triggerName is the Sensor trigger's name.
	triggerName = "agentworkflow"
)

// ObjectName is the name of the EventSource and the Sensor for a binding in the pipelines
// namespace: "pb-<namespace>-<name>", unique across namespaces.
func ObjectName(pb *platformv1beta1.PipelineBinding) string {
	return "pb-" + pb.Namespace + "-" + pb.Name
}

// RoleName is the Role/RoleBinding in the binding's namespace granting the sensor account
// "create agentworkflows".
func RoleName(pb *platformv1beta1.PipelineBinding) string { return "agentidp-sensor-" + pb.Name }

// WebhookURL is where a webhook EventSource accepts POSTs, in-cluster: Argo Events names the
// Service "<eventsource>-eventsource-svc".
func WebhookURL(pb *platformv1beta1.PipelineBinding, pipelinesNamespace string) string {
	endpoint := "/run"
	if pb.Spec.Events != nil && pb.Spec.Events.Webhook != nil && pb.Spec.Events.Webhook.Endpoint != "" {
		endpoint = pb.Spec.Events.Webhook.Endpoint
	}
	return fmt.Sprintf("http://%s-eventsource-svc.%s.svc.cluster.local:%d%s", ObjectName(pb), pipelinesNamespace, WebhookPort, endpoint)
}

func labels(pb *platformv1beta1.PipelineBinding) map[string]string {
	return map[string]string{LabelBinding: pb.Namespace + "." + pb.Name, LabelBindingNamespace: pb.Namespace}
}

// BuildEventSource renders the binding's EventSource in pipelinesNamespace: a calendar tick on
// the schedule, or a webhook on WebhookPort with its Service.
func BuildEventSource(pb *platformv1beta1.PipelineBinding, pipelinesNamespace string) (*unstructured.Unstructured, error) {
	ev := pb.Spec.Events
	if ev == nil {
		return nil, fmt.Errorf("PipelineBinding %s/%s has no events", pb.Namespace, pb.Name)
	}
	spec := map[string]any{}
	switch {
	case ev.Calendar != nil:
		spec["calendar"] = map[string]any{eventName: map[string]any{"schedule": ev.Calendar.Schedule}}
	case ev.Webhook != nil:
		endpoint := ev.Webhook.Endpoint
		if endpoint == "" {
			endpoint = "/run"
		}
		spec["service"] = map[string]any{"ports": []any{map[string]any{"port": int64(WebhookPort), "targetPort": int64(WebhookPort)}}}
		spec["webhook"] = map[string]any{eventName: map[string]any{"port": strconv.Itoa(WebhookPort), "endpoint": endpoint, "method": "POST"}}
	default:
		return nil, fmt.Errorf("PipelineBinding %s/%s events name neither calendar nor webhook", pb.Namespace, pb.Name)
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(EventSourceGVK)
	u.SetName(ObjectName(pb))
	u.SetNamespace(pipelinesNamespace)
	u.SetLabels(labels(pb))
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, err
	}
	return u, nil
}

// BuildSensor renders the binding's Sensor: one dependency on its EventSource, one Kubernetes
// trigger that creates an AgentWorkflow in the binding's namespace from target's spec, with
// the event's payload written into the first step's input (a webhook's body key, or a
// calendar tick's time), labelled back to the binding.
func BuildSensor(
	pb *platformv1beta1.PipelineBinding, target *platformv1beta1.AgentWorkflow, pipelinesNamespace, serviceAccount string,
) (*unstructured.Unstructured, error) {
	if pb.Spec.Events == nil || len(target.Spec.Steps) == 0 {
		return nil, fmt.Errorf("PipelineBinding %s/%s: events and a target with steps are required", pb.Namespace, pb.Name)
	}
	run := &platformv1beta1.AgentWorkflow{
		TypeMeta: metav1.TypeMeta{APIVersion: platformv1beta1.GroupVersion.String(), Kind: "AgentWorkflow"},
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: pb.Name + "-",
			Namespace:    pb.Namespace,
			Labels:       map[string]string{LabelBinding: pb.Namespace + "." + pb.Name, "platform.agentidp.io/event-target": target.Name},
		},
		Spec: *target.Spec.DeepCopy(),
	}
	runObj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(run)
	if err != nil {
		return nil, fmt.Errorf("converting the run template: %w", err)
	}
	delete(runObj, "status")

	dataKey := "eventTime"
	if pb.Spec.Events.Webhook != nil {
		key := pb.Spec.Events.Webhook.BodyKey
		if key == "" {
			key = "text"
		}
		dataKey = "body." + key
	}
	return sensor(pb, pipelinesNamespace, serviceAccount, runObj, []any{map[string]any{
		"src":  map[string]any{"dependencyName": dependencyName, "dataKey": dataKey},
		"dest": "spec.steps.0.input",
	}})
}

// BuildEvalSensor renders the Sensor for an events.target.eval binding: each event creates an
// EvalRun of the binding's evaluation in the binding's namespace, labelled back to the binding.
func BuildEvalSensor(pb *platformv1beta1.PipelineBinding, pipelinesNamespace, serviceAccount string) (*unstructured.Unstructured, error) {
	if pb.Spec.Events == nil || pb.Spec.Eval == nil {
		return nil, fmt.Errorf("PipelineBinding %s/%s: events and eval are required", pb.Namespace, pb.Name)
	}
	run := &platformv1beta1.EvalRun{
		TypeMeta: metav1.TypeMeta{APIVersion: platformv1beta1.GroupVersion.String(), Kind: "EvalRun"},
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: pb.Name + "-",
			Namespace:    pb.Namespace,
			Labels:       map[string]string{LabelBinding: pb.Namespace + "." + pb.Name},
		},
		Spec: platformv1beta1.EvalRunSpec{PipelineBindingRef: pb.Name},
	}
	runObj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(run)
	if err != nil {
		return nil, fmt.Errorf("converting the run template: %w", err)
	}
	delete(runObj, "status")
	return sensor(pb, pipelinesNamespace, serviceAccount, runObj, nil)
}

// sensor is the Sensor both targets share: one dependency on the binding's EventSource and a
// Kubernetes trigger creating runObj, with parameters copied from the event.
func sensor(
	pb *platformv1beta1.PipelineBinding, pipelinesNamespace, serviceAccount string, runObj map[string]any, parameters []any,
) (*unstructured.Unstructured, error) {
	k8s := map[string]any{"operation": "create", "source": map[string]any{"resource": runObj}}
	if parameters != nil {
		k8s["parameters"] = parameters
	}
	spec := map[string]any{
		"template": map[string]any{"serviceAccountName": serviceAccount},
		"dependencies": []any{map[string]any{
			"name": dependencyName, "eventSourceName": ObjectName(pb), "eventName": eventName,
		}},
		"triggers": []any{map[string]any{
			"template": map[string]any{"name": triggerName, "k8s": k8s},
		}},
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(SensorGVK)
	u.SetName(ObjectName(pb))
	u.SetNamespace(pipelinesNamespace)
	u.SetLabels(labels(pb))
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, err
	}
	return u, nil
}

// BuildSensorRole grants the sensor ServiceAccount (in pipelinesNamespace) the one verb its
// trigger needs in the binding's namespace: create agentworkflows, or evalruns for an eval target.
func BuildSensorRole(pb *platformv1beta1.PipelineBinding, pipelinesNamespace, serviceAccount string) (*rbacv1.Role, *rbacv1.RoleBinding) {
	resource := "agentworkflows"
	if pb.Spec.Events != nil && pb.Spec.Events.Target.Eval {
		resource = "evalruns"
	}
	role := &rbacv1.Role{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"},
		ObjectMeta: metav1.ObjectMeta{Name: RoleName(pb), Namespace: pb.Namespace, Labels: labels(pb)},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{platformv1beta1.GroupVersion.Group}, Resources: []string{resource}, Verbs: []string{"create"},
		}},
	}
	binding := &rbacv1.RoleBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"},
		ObjectMeta: metav1.ObjectMeta{Name: RoleName(pb), Namespace: pb.Namespace, Labels: labels(pb)},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: RoleName(pb)},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: serviceAccount, Namespace: pipelinesNamespace}},
	}
	return role, binding
}
