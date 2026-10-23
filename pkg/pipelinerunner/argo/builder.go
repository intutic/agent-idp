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
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/pipelinerunner"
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
	labels := map[string]string{
		platformv1beta1.LabelManaged:        "true",
		platformv1beta1.LabelOwnerKind:      owner.Kind,
		platformv1beta1.LabelOwnerNamespace: owner.Namespace,
		platformv1beta1.LabelOwnerName:      owner.Name,
	}
	if owner.UID != "" {
		labels[platformv1beta1.LabelOwnerUID] = owner.UID
	}
	wf.SetLabels(labels)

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

// applySubmitOptions mutates wf in place with namespace + (optionally) the Kueue
// queue-name pod label — the two submission-time concerns SubmitInline needs applied on
// top of an already-fully-built Workflow, mirroring buildWorkflow's own identical handling
// of these two fields for the templateRef case.
func applySubmitOptions(wf *unstructured.Unstructured, namespace string, opts pipelinerunner.SubmitOptions) {
	wf.SetNamespace(namespace)
	if opts.QueueName != "" {
		_ = unstructured.SetNestedMap(wf.Object,
			map[string]any{"labels": map[string]any{kueueQueueNameLabel: opts.QueueName}},
			"spec", "podMetadata")
	}
}

// argoNodeTypeSuspend is Argo's own status.nodes[].type value for a `suspend: {}` template
// node.
const argoNodeTypeSuspend = "Suspend"

// argoNodePhaseRunning is Argo's own status.nodes[].phase value for a Suspend node that is
// CURRENTLY suspended and awaiting resolution — verified live (kind, Argo Workflows
// v4.1.1, Aug 2026) by submitting a real DAG with a suspend node and reading its status
// back: a suspended node's phase is "Running", not e.g. "Pending"/"Suspended" as its own
// node TYPE name might suggest. Resume only ever targets a node genuinely in this state.
const argoNodePhaseRunning = "Running"

// findSuspendedNodeID searches wf's status.nodes for the ONE entry whose displayName
// matches nodeName (a DAG task's own `name` — Argo mirrors it verbatim into
// status.nodes[id].displayName, confirmed by the same live probe referenced above) and
// whose type/phase show it's an actually-suspended Suspend node right now. Returns the
// node's own synthetic status.nodes MAP KEY (its "id", a hash-based string distinct from
// both displayName and the dotted `name` field) — the exact key Resume's patch needs to
// target.
func findSuspendedNodeID(wf *unstructured.Unstructured, nodeName string) (string, error) {
	nodes, found, err := unstructured.NestedMap(wf.Object, "status", "nodes")
	if err != nil {
		return "", fmt.Errorf("reading status.nodes: %w", err)
	}
	if !found {
		return "", fmt.Errorf("workflow %s has no status.nodes yet", wf.GetName())
	}

	for id, raw := range nodes {
		node, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		displayName, _ := node["displayName"].(string)
		nodeType, _ := node["type"].(string)
		phase, _ := node["phase"].(string)
		if displayName == nodeName && nodeType == argoNodeTypeSuspend {
			if phase != argoNodePhaseRunning {
				return "", fmt.Errorf("node %q in Workflow %s is not currently suspended (phase=%q)", nodeName, wf.GetName(), phase)
			}
			return id, nil
		}
	}
	return "", fmt.Errorf("no suspended node named %q found in Workflow %s", nodeName, wf.GetName())
}

// NodeStatus is one Argo DAG node's own observed state, as returned by Runner.Nodes.
type NodeStatus struct {
	// Type is Argo's own status.nodes[].type (e.g. "Pod", "Suspend", "DAG").
	Type string
	// Phase is Argo's own raw status.nodes[].phase value (Pending/Running/Succeeded/
	// Failed/Error/Skipped/Omitted) — untranslated, unlike Status's PhasePending/.../
	// PhaseFailed: a caller reading individual step nodes (M19's AgentWorkflowReconciler)
	// needs to distinguish e.g. a genuinely-suspended Suspend node (phase "Running" — see
	// argoNodePhaseRunning's own doc) from a plain running Pod node, which Status's coarser
	// four-value vocabulary was never designed to carry.
	Phase string
	// StartedAt/FinishedAt mirror the node's own timestamps, nil if not yet set.
	StartedAt  *time.Time
	FinishedAt *time.Time
	// Outputs holds this node's own output parameters (name -> value) — empty for a node
	// that declares none (every Suspend/DAG node) or hasn't produced them yet.
	Outputs map[string]string
}

// argoTimestampLayout is Argo's own wire format for status.nodes[].startedAt/finishedAt —
// the same RFC3339 layout buildResumePatch writes back.
const argoTimestampLayout = time.RFC3339

// parseNodes extracts every entry of wf's status.nodes into a displayName-keyed map. A node
// missing displayName (should not happen for a real Argo node, but unstructured data is
// never fully trusted) is skipped rather than silently overwriting another entry under an
// empty-string key.
func parseNodes(wf *unstructured.Unstructured) map[string]NodeStatus {
	nodes, found, err := unstructured.NestedMap(wf.Object, "status", "nodes")
	if err != nil || !found {
		return map[string]NodeStatus{}
	}

	out := make(map[string]NodeStatus, len(nodes))
	for _, raw := range nodes {
		node, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		displayName, _ := node["displayName"].(string)
		if displayName == "" {
			continue
		}
		status := NodeStatus{
			Type:       stringField(node, "type"),
			Phase:      stringField(node, "phase"),
			StartedAt:  parseNodeTimestamp(node, "startedAt"),
			FinishedAt: parseNodeTimestamp(node, "finishedAt"),
			Outputs:    parseNodeOutputs(node),
		}
		out[displayName] = status
	}
	return out
}

func stringField(node map[string]any, key string) string {
	v, _ := node[key].(string)
	return v
}

func parseNodeTimestamp(node map[string]any, key string) *time.Time {
	raw, _ := node[key].(string)
	if raw == "" {
		return nil
	}
	t, err := time.Parse(argoTimestampLayout, raw)
	if err != nil {
		return nil
	}
	return &t
}

// parseNodeOutputs reads one node's own outputs.parameters into a name->value map, the same
// shape Runner.Outputs reads off the entrypoint node specifically.
func parseNodeOutputs(node map[string]any) map[string]string {
	outputs, ok := node["outputs"].(map[string]any)
	if !ok {
		return map[string]string{}
	}
	params, ok := outputs["parameters"].([]any)
	if !ok {
		return map[string]string{}
	}
	out := make(map[string]string, len(params))
	for _, p := range params {
		entry, ok := p.(map[string]any)
		if !ok {
			continue
		}
		name, _ := entry[jsonKeyName].(string)
		value, _ := entry[jsonKeyValue].(string)
		if name != "" {
			out[name] = value
		}
	}
	return out
}

// buildResumePatch returns the raw JSON merge-patch document flipping nodeID's phase to
// Succeeded — the exact mutation `argo resume --node-field-selector displayName=<name>`
// performs, verified live (see argoNodePhaseRunning's own doc): a plain JSON merge patch
// against the Workflow's status (NOT a server-side-apply patch the way Cancel's
// spec.shutdown patch is — verified live that a plain merge patch is what actually took
// effect here; status is a field Argo's own controller otherwise owns outright, and SSA
// against a single leaf of it risks a field-ownership fight this simpler patch avoids).
func buildResumePatch(nodeID string, finishedAt time.Time) []byte {
	patch, _ := json.Marshal(map[string]any{
		"status": map[string]any{
			"nodes": map[string]any{
				nodeID: map[string]any{
					"phase":      "Succeeded",
					"finishedAt": finishedAt.UTC().Format(time.RFC3339),
				},
			},
		},
	})
	return patch
}
