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

// Package agentworkflow compiles an AgentWorkflow's spec.steps into a real, standalone
// Argo Workflow (M19) — one DAG task per step (template: run-agent, a first-party
// cmd/a2acaller pod driving that step's own A2A message/send call against the gateway),
// plus one `suspend` DAG task per step carrying an approvalGate, inserted between that
// step's own declared dependencies and its own task.
//
// Unlike pkg/pipelinerunner/argo's own buildWorkflow (a workflowTemplateRef + parameters
// reference into ONE fixed, pre-existing ClusterWorkflowTemplate — right for ModelBuild's
// single, unchanging pipeline shape), Compile here renders a FULLY INLINE
// spec.entrypoint/templates every time: an AgentWorkflow's DAG shape (node count, edges,
// which steps carry a gate) is entirely dynamic per instance, so there is no one fixed
// template it could parameterize into.
//
// Every object this package builds is a minimal unstructured.Unstructured, matching
// pkg/pipelinerunner/argo's own SSA-discipline convention (see that package's doc) — this
// package explicitly imports it only for the shared Workflow GVK, never argo-workflows'
// own typed client types.
package agentworkflow

import (
	"fmt"
	"regexp"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/pipelinerunner/argo"
)

// Template names used inside every compiled Workflow.
const (
	entrypointTemplate   = "main"
	runAgentTemplate     = "run-agent"
	approvalGateTemplate = "approval-gate"
)

// outputParamName/outputPath are cmd/a2acaller's own output contract: it writes its step's
// final A2A result to outputPath, which every run-agent template declares as its own
// outputs.parameters[outputParamName].valueFrom.path — the standard Argo "read a file the
// container wrote" output mechanism.
const (
	outputParamName = "output"
	outputPath      = "/tmp/output.json"
)

// defaultTimeoutSeconds mirrors AgentWorkflowStepSpec.TimeoutSeconds' own CRD default —
// used only as a belt-and-suspenders fallback if Compile is ever called against a step
// whose default hasn't been structurally applied yet (e.g. a hand-built test fixture),
// since activeDeadlineSeconds must never be rendered as an empty/zero string.
const defaultTimeoutSeconds = 300

// placeholderPattern matches AgentWorkflowStep.Input's own "{{steps.<name>.output}}"
// syntax.
var placeholderPattern = regexp.MustCompile(`\{\{steps\.([A-Za-z0-9_-]+)\.output\}\}`)

// substituteInput translates every {{steps.<name>.output}} placeholder in input into
// Argo's own real DAG-task output-reference syntax
// ("{{tasks.<name>.outputs.parameters.output}}") — a compile-time TEXT substitution only;
// Argo's own template engine resolves the actual referenced VALUE at workflow execution
// time, this package never reads or computes it. Deliberately does not validate that <name>
// is one of this step's own declared dependencies (Argo's DAG engine can only resolve
// "tasks.X.outputs" for an X actually in the referencing task's dependency chain — an
// input template referencing a step that ISN'T a dependency fails at Argo's own template
// render step, a real but honest runtime gap this package doesn't pre-empt; see the
// package doc's own "entirely dynamic per instance" framing for why an MVP compiler leaves
// this one cross-check to Argo itself rather than re-implementing its resolution rules).
func substituteInput(input string) string {
	return placeholderPattern.ReplaceAllString(input, "{{tasks.$1.outputs.parameters.output}}")
}

// TaskID is the deterministic A2A context/task identity for one AgentWorkflow step:
// "awf-<workflow-uid>-<step-name>". cmd/a2acaller reuses this EXACT value as both its A2A
// contextId and its own message-dedup key on every retried pod (see that binary's own doc)
// — the plan's own idempotency contract, so a retried step's A2A call always lands in the
// SAME conversation rather than spawning a parallel one. Requires aw to already carry a
// real UID (i.e. already persisted) — a zero UID would make every step's identity
// collide across every not-yet-created AgentWorkflow, defeating the whole point.
func TaskID(aw *platformv1beta1.AgentWorkflow, stepName string) string {
	return fmt.Sprintf("awf-%s-%s", aw.UID, stepName)
}

// approvalGateTaskName is the DAG task name for step's inserted suspend node.
func approvalGateTaskName(stepName string) string { return stepName + "-approval" }

// CompileOptions carries the deployment-specific configuration Compile needs beyond aw
// itself — operator/chart-level knobs (which a2acaller image, which shared gateway) a
// workflow author never controls per-workflow, kept separate from AgentWorkflowSpec for
// the same reason SandboxReconciler.SystemNamespace/GuardianImage aren't spec fields.
type CompileOptions struct {
	// A2ACallerImage is the cmd/a2acaller image reference every step's run-agent template
	// uses.
	// +required
	A2ACallerImage string
	// GatewayName/GatewayNamespace locate the shared gateway every step's A2A call
	// targets — see pkg/gateway.Endpoint's identical two fields.
	GatewayName      string
	GatewayNamespace string
	// GatewayAudience is the audience of the projected service-account token every step
	// presents to the gateway (P7); empty is gateway.DefaultAudience.
	GatewayAudience string
}

// gatewayTokenDir is where a step's projected token for the gateway is mounted.
const gatewayTokenDir = "/var/run/secrets/agentidp/gateway"

// gatewayTokenTTL is the projected token's lifetime; the kubelet refreshes it well before.
const gatewayTokenTTL = 3600

// Compile renders aw into a full, standalone Argo Workflow. aw must already be persisted
// (have a real UID) — see TaskID's own doc.
func Compile(aw *platformv1beta1.AgentWorkflow, opts CompileOptions) (*unstructured.Unstructured, error) {
	if aw.UID == "" {
		return nil, fmt.Errorf("compiling AgentWorkflow %s/%s: object has no UID yet — it must be created/persisted before compiling", aw.Namespace, aw.Name)
	}
	if opts.A2ACallerImage == "" {
		return nil, fmt.Errorf("compiling AgentWorkflow %s/%s: CompileOptions.A2ACallerImage is required", aw.Namespace, aw.Name)
	}

	tasks := make([]any, 0, len(aw.Spec.Steps)*2)
	for _, step := range aw.Spec.Steps {
		deps := step.Dependencies

		if step.ApprovalGate != nil {
			gateTask := map[string]any{"name": approvalGateTaskName(step.Name), "template": approvalGateTemplate}
			if len(deps) > 0 {
				gateTask["dependencies"] = stringsToAny(deps)
			}
			tasks = append(tasks, gateTask)
			deps = []string{approvalGateTaskName(step.Name)}
		}

		timeoutSeconds := defaultTimeoutSeconds
		if step.TimeoutSeconds != nil {
			timeoutSeconds = int(*step.TimeoutSeconds)
		}

		task := map[string]any{
			"name":     step.Name,
			"template": runAgentTemplate,
			"arguments": map[string]any{
				"parameters": []any{
					map[string]any{"name": "agentNamespace", "value": aw.Namespace},
					map[string]any{"name": "agentRef", "value": step.AgentRef},
					map[string]any{"name": "input", "value": substituteInput(step.Input)},
					map[string]any{"name": "taskID", "value": TaskID(aw, step.Name)},
					map[string]any{"name": "timeoutSeconds", "value": fmt.Sprintf("%d", timeoutSeconds)},
				},
			},
		}
		if len(deps) > 0 {
			task["dependencies"] = stringsToAny(deps)
		}
		tasks = append(tasks, task)
	}

	wf := &unstructured.Unstructured{}
	wf.SetGroupVersionKind(argo.WorkflowGVK)
	wf.SetGenerateName(aw.Name + "-")
	wf.SetLabels(map[string]string{
		platformv1beta1.LabelManaged:        "true",
		platformv1beta1.LabelOwnerKind:      "AgentWorkflow",
		platformv1beta1.LabelOwnerNamespace: aw.Namespace,
		platformv1beta1.LabelOwnerName:      aw.Name,
		platformv1beta1.LabelOwnerUID:       string(aw.UID),
	})

	spec := map[string]any{
		"entrypoint": entrypointTemplate,
		"templates": []any{
			map[string]any{
				"name": entrypointTemplate,
				"dag":  map[string]any{"tasks": tasks},
			},
			buildRunAgentTemplate(opts),
			map[string]any{"name": approvalGateTemplate, "suspend": map[string]any{}},
		},
	}
	if err := unstructured.SetNestedMap(wf.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building Workflow spec: %w", err)
	}
	return wf, nil
}

// buildRunAgentTemplate is the ONE shared container template every step's DAG task
// references (with its own per-task arguments) — a2acaller reads its whole configuration
// from CLI flags rendered from Argo's own {{inputs.parameters.*}} substitution, never from
// a mounted ConfigMap/env var, since it has no per-agent identity to key one on ahead of
// time (unlike guardian, which IS injected per-agent).
func buildRunAgentTemplate(opts CompileOptions) map[string]any {
	audience := opts.GatewayAudience
	if audience == "" {
		audience = gateway.DefaultAudience
	}
	return map[string]any{
		"name": runAgentTemplate,
		"inputs": map[string]any{
			"parameters": []any{
				map[string]any{"name": "agentNamespace"},
				map[string]any{"name": "agentRef"},
				map[string]any{"name": "input"},
				map[string]any{"name": "taskID"},
				map[string]any{"name": "timeoutSeconds"},
			},
		},
		"activeDeadlineSeconds": "{{inputs.parameters.timeoutSeconds}}",
		"container": map[string]any{
			"image":   opts.A2ACallerImage,
			"command": []any{"/a2acaller"},
			"args": []any{
				"--gateway-name=" + opts.GatewayName,
				"--gateway-namespace=" + opts.GatewayNamespace,
				"--agent-namespace={{inputs.parameters.agentNamespace}}",
				"--agent-ref={{inputs.parameters.agentRef}}",
				"--input={{inputs.parameters.input}}",
				"--context-id={{inputs.parameters.taskID}}",
				"--output-path=" + outputPath,
				"--token-file=" + gatewayTokenDir + "/token",
			},
			"volumeMounts": []any{map[string]any{"name": "gateway-token", "mountPath": gatewayTokenDir, "readOnly": true}},
		},
		// The step's own identity for the gateway, which requires a caller's JWT (P7): the
		// workflow pod's service account, as a token for the gateway's audience only.
		"volumes": []any{map[string]any{
			"name": "gateway-token",
			"projected": map[string]any{"sources": []any{map[string]any{
				"serviceAccountToken": map[string]any{"audience": audience, "expirationSeconds": int64(gatewayTokenTTL), "path": "token"},
			}}},
		}},
		"outputs": map[string]any{
			"parameters": []any{
				map[string]any{
					"name":      outputParamName,
					"valueFrom": map[string]any{"path": outputPath},
				},
			},
		},
	}
}

func stringsToAny(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}
