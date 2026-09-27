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

package kagent

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/harness"
)

// AgentName is the deterministic name of the kagent Agent generated for ma — the same as
// ma's own name, so the A2A endpoint URL is a pure function of (namespace, name).
func AgentName(ma *platformv1beta1.ManagedAgent) string {
	return ma.Name
}

// BuildDeclarativeAgent renders a kagent Agent (type: Declarative) for harness.type ==
// "Declarative", as a minimal unstructured object. mcpTools (M13) are pre-built
// declarative.tools[] entries — see BuildMCPServerToolEntry — for every
// RemoteMCPServer/MCPServer-kind ManagedAgentSpec.Tools entry the caller has already
// resolved as Bound (see internal/controller.resolveAgentTools). Service-kind tools have no
// kagent-native representation and are silently omitted here — a Declarative agent cannot
// reach them (kagent's Agent CRD has no generic HTTP-service tool type); only sandboxed and
// BYO harnesses, which run their own process and can speak an arbitrary protocol, get
// Service tools via env vars instead (harness.BuildEnv).
func BuildDeclarativeAgent(ma *platformv1beta1.ManagedAgent, mcpTools []map[string]any) (*unstructured.Unstructured, error) {
	declarative := map[string]any{
		"modelConfig": ModelConfigName(ma),
		"stream":      false,
		// Code execution belongs in agent-sandbox (M5), never in kagent's own runtime pod.
		"executeCodeBlocks": false,
	}
	if ma.Spec.Harness.SystemMessage != "" {
		declarative["systemMessage"] = ma.Spec.Harness.SystemMessage
	}
	if replicas := ma.Spec.Replicas; replicas != nil {
		declarative["deployment"] = map[string]any{"replicas": int64(*replicas), "labels": agentPodLabels(ma)}
	} else {
		declarative["deployment"] = map[string]any{"labels": agentPodLabels(ma)}
	}
	if len(mcpTools) > 0 {
		tools := make([]any, len(mcpTools))
		for i, t := range mcpTools {
			tools[i] = t
		}
		declarative["tools"] = tools
	}

	spec := map[string]any{
		jsonKeyType:   agentTypeDeclarative,
		"declarative": declarative,
	}
	return newAgentObject(ma, spec)
}

// BuildBYOAgent renders a kagent Agent (type: BYO) for harness.type == "Custom" (or a
// harness catalog type mapped to a first-party image running the BYO A2A contract — see
// images/harness-echo), as a minimal unstructured object. The image's wire contract (A2A
// on port 8080, agent-card + JSON-RPC "message/send") is documented once, canonically, in
// pkg/harness/contract.go — shared with the sandboxed path since M15 unified both onto the
// same protocol; this doc used to duplicate it before that unification.
//
// Unlike Declarative agents, kagent's BYO Agent has no modelConfig field at all — the
// image brings its own model client. modelBaseURL is therefore passed straight through as
// the AGENTIDP_MODEL_BASE_URL env var; the harness sub-reconciler resolves it the same way
// the model sub-reconciler resolves a Declarative agent's ModelConfig base URL (both call
// the identical resolution logic independently — see the operator-level BaseURLOverride
// this milestone uses for kind/CI e2e; M7's router replaces it in production). a2aURL (M15)
// becomes the harness's AGENTIDP_A2A_URL env var — see harness.BuildEnv's doc.
func BuildBYOAgent(
	ma *platformv1beta1.ManagedAgent, image, modelBaseURL, modelName string, tools []harness.ResolvedTool, a2aURL, egressProxyURL string,
) (*unstructured.Unstructured, error) {
	if image == "" {
		return nil, fmt.Errorf("BuildBYOAgent: image must not be empty")
	}

	deployment := map[string]any{
		"image":  image,
		"labels": agentPodLabels(ma),
	}
	if replicas := ma.Spec.Replicas; replicas != nil {
		deployment["replicas"] = int64(*replicas)
	}
	// kagent's BYO deployment takes the entrypoint as one string (cmd) and the rest as args,
	// so a Pod-style command splits: its first element is cmd, the others lead args.
	if cmd := ma.Spec.Harness.Command; len(cmd) > 0 {
		deployment["cmd"] = cmd[0]
	}
	var args []any
	if len(ma.Spec.Harness.Command) > 1 {
		for _, a := range ma.Spec.Harness.Command[1:] {
			args = append(args, a)
		}
	}
	for _, a := range ma.Spec.Harness.Args {
		args = append(args, a)
	}
	if len(args) > 0 {
		deployment["args"] = args
	}
	env := harness.BuildEnv(ma, modelBaseURL, modelName, tools, a2aURL)
	env = append(env, harness.ProxyEnv(egressProxyURL)...)
	userEnv, err := harness.UserEnv(ma.Spec.Harness)
	if err != nil {
		return nil, err
	}
	env = append(env, userEnv...)
	if len(env) > 0 {
		deployment["env"] = env
	}

	spec := map[string]any{
		jsonKeyType: agentTypeBYO,
		"byo": map[string]any{
			"deployment": deployment,
		},
	}
	return newAgentObject(ma, spec)
}

func newAgentObject(
	ma *platformv1beta1.ManagedAgent, spec map[string]any,
) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(AgentGVK)
	u.SetName(AgentName(ma))
	u.SetNamespace(ma.Namespace)
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building Agent spec: %w", err)
	}
	return u, nil
}

// AgentReady reads the Ready condition off a live kagent Agent object. Falls back to
// Accepted when no Ready condition is present at all yet (a freshly-created Agent may not
// have reported one on its first pass).
func AgentReady(u *unstructured.Unstructured) (bool, string) {
	if hasCondition(u, conditionReady) {
		return conditionStatus(u, conditionReady)
	}
	return conditionStatus(u, conditionAccepted)
}

func hasCondition(u *unstructured.Unstructured, condType string) bool {
	conditions, found, err := unstructured.NestedSlice(u.Object, "status", "conditions")
	if err != nil || !found {
		return false
	}
	for _, c := range conditions {
		if cm, ok := c.(map[string]any); ok && cm[jsonKeyType] == condType {
			return true
		}
	}
	return false
}

// AgentEndpoint returns the in-cluster A2A endpoint URL for ma's generated Agent, served
// through kagent-controller's shared gateway (verified empirically — there is no useful
// per-agent Service endpoint for invocation purposes; kagent-controller proxies to
// whichever backend, kagent-engine-managed or BYO, based on the URL path).
func AgentEndpoint(ma *platformv1beta1.ManagedAgent, kagentNamespace string) string {
	if kagentNamespace == "" {
		kagentNamespace = DefaultNamespace
	}
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/api/a2a/%s/%s",
		ControllerServiceName, kagentNamespace, ControllerPort, ma.Namespace, AgentName(ma))
}

// agentPodLabels is stamped on the pods kagent 0.10.x runs for a ManagedAgent
// (Agent.spec.*.deployment.labels): the operator's own agent label, so the pods have an
// identity network policies and selectors can name — kagent's own labels are kagent's.
func agentPodLabels(ma *platformv1beta1.ManagedAgent) map[string]any {
	return map[string]any{platformv1beta1.LabelAgent: ma.Name}
}
