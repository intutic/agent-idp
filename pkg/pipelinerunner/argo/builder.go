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

package argo

import (
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/pipelinerunner"
)

// kueueQueueNameLabel is the label Kueue's plain-Pod integration reads to admit a pod
// against a specific LocalQueue — set on Workflow spec.podMetadata (applying to every pod
// the Workflow creates, not the Workflow object itself, since Kueue has no native
// Workflow-kind integration — see charts/agent-idp/README.md's Kueue/Volcano section).
const kueueQueueNameLabel = "kueue.x-k8s.io/queue-name"

// buildWorkflow renders a Workflow (argoproj.io/v1alpha1) referencing the
// ClusterWorkflowTemplate named templateRef, as a minimal unstructured object — only the
// fields this adapter manages (see the package doc's SSA-discipline note). Uses
// generateName rather than a caller-supplied name: Submit's caller (a ModelArtifact/
// ModelBuild reconciler) is responsible for idempotency by recording the returned RunRef.Name
// in its own status and never calling Submit again once one exists, so a server-assigned
// unique name is simpler than this package inventing its own collision-free scheme.
// queueName is empty for a run that shouldn't be Kueue-managed (Kueue disabled, or this
// template's owner opted out — see ModelBuildReconciler/ModelArtifactReconciler's own
// docs for who passes what).
func buildWorkflow(
	templateRef, namespace string, params map[string]string, owner pipelinerunner.OwnerRef, queueName string,
) *unstructured.Unstructured {
	wf := &unstructured.Unstructured{}
	wf.SetGroupVersionKind(WorkflowGVK)
	wf.SetGenerateName(templateRef + "-")
	wf.SetNamespace(namespace)
	wf.SetLabels(map[string]string{
		platformv1alpha1.LabelManaged:        "true",
		platformv1alpha1.LabelOwnerKind:      owner.Kind,
		platformv1alpha1.LabelOwnerNamespace: owner.Namespace,
		platformv1alpha1.LabelOwnerName:      owner.Name,
	})

	spec := map[string]any{
		"workflowTemplateRef": map[string]any{
			jsonKeyName:    templateRef,
			"clusterScope": true,
		},
	}
	if len(params) > 0 {
		spec["arguments"] = map[string]any{"parameters": buildParameters(params)}
	}
	if queueName != "" {
		spec["podMetadata"] = map[string]any{
			"labels": map[string]any{kueueQueueNameLabel: queueName},
		}
	}
	_ = unstructured.SetNestedMap(wf.Object, spec, "spec")

	return wf
}

// buildParameters renders params as Argo's []{name, value} parameter list, sorted by name
// for deterministic output (map iteration order is otherwise random, which would make
// every Submit call produce a spuriously different Workflow spec in tests/logs).
func buildParameters(params map[string]string) []any {
	names := make([]string, 0, len(params))
	for k := range params {
		names = append(names, k)
	}
	slices.Sort(names)

	out := make([]any, 0, len(params))
	for _, name := range names {
		out = append(out, map[string]any{jsonKeyName: name, jsonKeyValue: params[name]})
	}
	return out
}

// jsonKeyName/jsonKeyValue are the map keys used both when building parameters (Argo's
// []{name, value} shape) and when reading them back off a Workflow's outputs.
const (
	jsonKeyName  = "name"
	jsonKeyValue = "value"
)

// terminateShutdownStrategy is Argo's spec.shutdown value that terminates all running/
// pending nodes but still lets already-succeeded outputs and the recorded status persist —
// the correct value for Cancel (as opposed to "Stop", which only halts new nodes).
const terminateShutdownStrategy = "Terminate"

// buildShutdownPatch returns a strategic-merge-shaped unstructured patch setting
// spec.shutdown, for Cancel.
func buildShutdownPatch(name, namespace string) *unstructured.Unstructured {
	wf := &unstructured.Unstructured{}
	wf.SetGroupVersionKind(WorkflowGVK)
	wf.SetName(name)
	wf.SetNamespace(namespace)
	_ = unstructured.SetNestedField(wf.Object, terminateShutdownStrategy, "spec", "shutdown")
	return wf
}

// workflowPhase reads status.phase/status.message off a Workflow object.
func workflowPhase(wf *unstructured.Unstructured) (string, string) {
	phase, _, _ := unstructured.NestedString(wf.Object, "status", "phase")
	message, _, _ := unstructured.NestedString(wf.Object, "status", "message")
	return phase, message
}
