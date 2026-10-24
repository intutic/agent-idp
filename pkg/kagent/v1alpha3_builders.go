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
	"regexp"
	"strconv"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/harness"
)

// kagent v1alpha3 (kagent 1.0, api.kagent.dev) renders a ManagedAgent as an AgentTemplate (the
// behaviour: prompt, model, tools), one Harness per ManagedAgent (the runtime: kagent's own ADK
// image or a byo image, the Substrate worker pool, the snapshot location), and an Agent naming
// both, the object kagent compiles into a runtime revision and runs Sessions of. Per decision
// (a) in docs/roadmap/kagent-v1-mapping.md, each agent gets its own runtime, which is where this
// platform's isolation and metering attach.
//
// Verified against the 1.0.0-alpha16 CRDs (vendored under test/crds/external):
//   - Harness.spec requires workload (image, DIGEST-PINNED by regex) and substrate
//     (workerPoolRef.name, snapshotPolicy.location), and exactly one of kagent/claude/codex/byo;
//     env takes literal values only;
//   - Agent.spec requires harnessRef and template (ref or inline), and takes egressPolicyRefs;
//   - AgentTemplate.spec.tools[].mcp.server must be kind RemoteMCPServer with no apiGroup;
//   - Agent.status carries the Ready condition and latestSuccessfulRevision; AgentTemplate has
//     no status.

// AgentLabelKey is the label an AgentTemplate carries so its Harness admits it and nothing
// else. Its value is the ManagedAgent's name, which must therefore be a valid label value.
const AgentLabelKey = "platform.agentidp.io/agent"

// digestPinned is Harness.spec.workload.image's CRD pattern.
var digestPinned = regexp.MustCompile(`^[^[:space:]@]+@sha256:[a-f0-9]{64}$`)

// maxLabelValue is Kubernetes' label value length limit.
const maxLabelValue = 63

// AgentTemplateName and HarnessName are deterministic, derived from the ManagedAgent, as is the
// Agent's own name (AgentName).
func AgentTemplateName(ma *platformv1beta1.ManagedAgent) string { return ma.Name }
func HarnessName(ma *platformv1beta1.ManagedAgent) string       { return ma.Name + "-harness" }

// HarnessInputs is the platform configuration a v1alpha3 Harness needs and a ManagedAgent
// cannot supply: kagent's digest-pinned ADK image, the Substrate WorkerPool (in the agent's
// namespace) and the snapshot location. All three come from the operator's KAGENT_* settings.
type HarnessInputs struct {
	WorkloadImage    string
	WorkerPool       string
	SnapshotLocation string
}

// Validate reports the first missing or malformed input, in the words a condition message
// should carry.
func (in HarnessInputs) Validate() error {
	switch {
	case in.WorkloadImage == "":
		return fmt.Errorf("KAGENT_ADK_IMAGE is unset: kagent v1alpha3 Harnesses need kagent's digest-pinned ADK image")
	case !digestPinned.MatchString(in.WorkloadImage):
		return fmt.Errorf("KAGENT_ADK_IMAGE %q is not digest-pinned (kagent v1alpha3 requires <repo>@sha256:<64 hex>)", in.WorkloadImage)
	case in.WorkerPool == "":
		return fmt.Errorf("KAGENT_WORKER_POOL is unset: a Harness must name the Substrate WorkerPool its actors run in")
	case in.SnapshotLocation == "":
		return fmt.Errorf("KAGENT_SNAPSHOT_LOCATION is unset: a Harness must name where Substrate stores golden snapshots")
	}
	return nil
}

// BuildAgentTemplate renders ma's v1alpha3 AgentTemplate: the system prompt, the ModelConfig
// this adapter also renders (ModelConfigName), and the MCP tool bindings (BuildMCPToolBinding)
// the caller resolved. It carries AgentLabelKey=ma.Name, the label its Harness selects on.
func BuildAgentTemplate(api API, ma *platformv1beta1.ManagedAgent, mcpTools []map[string]any) (*unstructured.Unstructured, error) {
	if len(ma.Name) > maxLabelValue {
		return nil, fmt.Errorf("ManagedAgent name %q is %d characters; kagent v1alpha3 binds template to harness through a label, which caps names at %d",
			ma.Name, len(ma.Name), maxLabelValue)
	}
	spec := map[string]any{
		"modelConfig": map[string]any{"name": ModelConfigName(ma)},
	}
	if ma.Spec.Harness.SystemMessage != "" {
		spec["systemPrompt"] = ma.Spec.Harness.SystemMessage
	}
	if len(mcpTools) > 0 {
		tools := make([]any, len(mcpTools))
		for i, t := range mcpTools {
			tools[i] = t
		}
		spec["tools"] = tools
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(api.AgentTemplateGVK())
	u.SetName(AgentTemplateName(ma))
	u.SetNamespace(ma.Namespace)
	u.SetLabels(map[string]string{AgentLabelKey: ma.Name})
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building AgentTemplate spec: %w", err)
	}
	return u, nil
}

// BuildMCPToolBinding renders one AgentTemplate.spec.tools[] entry for a RemoteMCPServer.
// toolNames, when non-empty, restricts the tools exposed from that server. requireApproval is
// left unset on purpose: approvals are this platform's ApprovalPolicy (M18), enforced at the
// gateway, not a per-tool flag inside the runtime.
func BuildMCPToolBinding(serverName string, toolNames []string) map[string]any {
	mcp := map[string]any{
		"server": map[string]any{"kind": "RemoteMCPServer", "name": serverName},
	}
	if len(toolNames) > 0 {
		names := make([]any, len(toolNames))
		for i, n := range toolNames {
			names[i] = n
		}
		mcp["tools"] = names
	}
	return map[string]any{"mcp": mcp}
}

// BuildKagentHarness renders ma's own Harness running kagent's ADK runtime (`kagent: {}`):
// one per ManagedAgent, admitting exactly the AgentTemplate BuildAgentTemplate labelled.
// ManagedAgent.spec.replicas has no home here — capacity is the WorkerPool's — so callers
// surface it as ignored rather than pretend.
//
// A harness of this platform's own (Custom, or a HarnessClass) is rendered by BuildBYOHarness.
func BuildKagentHarness(api API, ma *platformv1beta1.ManagedAgent, in HarnessInputs) (*unstructured.Unstructured, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}
	return buildHarness(api, ma, in, map[string]any{"kagent": map[string]any{}, "workload": map[string]any{"image": in.WorkloadImage}})
}

// BridgeCommand is where every byo-capable harness image carries arc-kagent-bridge
// (sdk/go/arc/cmd/arc-kagent-bridge), the entrypoint that runs an Agent Runtime Contract harness
// as a kagent byo runtime.
const BridgeCommand = "/usr/local/bin/arc-kagent-bridge"

// BuildBYOHarness renders ma's own byo Harness running an Agent Runtime Contract harness through
// arc-kagent-bridge: kagent's byo runtime serves A2A gRPC on :80 with /readyz on :8081 and keeps
// credentials out of env, which the bridge does on the harness's behalf -- it runs the harness's
// command (after "--") as its child with the contract's environment built from kagent's config.
// The image must be digest-pinned (kagent's CRD); env is literal values only (kagent refuses
// credential references for byo); a2aURL, when set, is the agent's gateway address.
func BuildBYOHarness(api API, ma *platformv1beta1.ManagedAgent, in HarnessInputs, c harness.Container, a2aURL string) (*unstructured.Unstructured, error) {
	if in.WorkerPool == "" || in.SnapshotLocation == "" {
		return nil, fmt.Errorf("kagent v1alpha3 needs a Substrate WorkerPool and a snapshot location")
	}
	if !digestPinned.MatchString(c.Image) {
		return nil, fmt.Errorf("image %q must be pinned by digest (<repo>@sha256:<64 hex>) to run as a kagent byo Harness", c.Image)
	}
	if len(c.Command) == 0 {
		return nil, fmt.Errorf("a kagent byo Harness needs the harness's command, which kagent runs after %s --", BridgeCommand)
	}
	args := append(append([]any{"--"}, anySlice(c.Command)...), anySlice(c.Args)...)
	env := []any{}
	for _, e := range c.Env {
		if e.ValueFrom != nil {
			return nil, fmt.Errorf("env %s: a kagent byo Harness takes literal values only", e.Name)
		}
		env = append(env, map[string]any{"name": e.Name, "value": e.Value})
	}
	if a2aURL != "" {
		env = append(env, map[string]any{"name": harness.A2AURLEnvVar, "value": a2aURL})
	}
	if t := ma.Spec.Harness.TurnTimeoutSeconds; t != nil {
		env = append(env, map[string]any{"name": harness.TurnTimeoutEnvVar, "value": strconv.Itoa(int(*t))})
	}
	spec := map[string]any{
		"byo":      map[string]any{},
		"workload": map[string]any{"image": c.Image, "command": []any{BridgeCommand}, "args": args},
	}
	if len(env) > 0 {
		spec["env"] = env
	}
	return buildHarness(api, ma, in, spec)
}

func anySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// buildHarness completes a Harness spec with what every runtime shares: the Substrate worker pool
// and snapshot location.
func buildHarness(api API, ma *platformv1beta1.ManagedAgent, in HarnessInputs, spec map[string]any) (*unstructured.Unstructured, error) {
	if len(ma.Name) > maxLabelValue {
		return nil, fmt.Errorf("ManagedAgent name %q exceeds the %d-character label value the Harness selects on", ma.Name, maxLabelValue)
	}
	spec["substrate"] = map[string]any{
		"workerPoolRef":  map[string]any{"name": in.WorkerPool},
		"snapshotPolicy": map[string]any{"location": in.SnapshotLocation},
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(api.HarnessGVK())
	u.SetName(HarnessName(ma))
	u.SetNamespace(ma.Namespace)
	u.SetLabels(map[string]string{AgentLabelKey: ma.Name})
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building Harness spec: %w", err)
	}
	return u, nil
}

// BuildAgent renders ma's v1alpha3 Agent, naming its own Harness and AgentTemplate. It selects
// no EgressPolicy: kagent infers egress for the model's and each RemoteMCPServer's origin, which
// is everything an agent of this platform reaches on this path.
func BuildAgent(api API, ma *platformv1beta1.ManagedAgent) (*unstructured.Unstructured, error) {
	spec := map[string]any{
		"harnessRef": map[string]any{"name": HarnessName(ma)},
		"template":   map[string]any{"ref": map[string]any{"name": AgentTemplateName(ma)}},
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(api.AgentGVK())
	u.SetName(AgentName(ma))
	u.SetNamespace(ma.Namespace)
	u.SetLabels(map[string]string{AgentLabelKey: ma.Name})
	if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
		return nil, fmt.Errorf("building Agent spec: %w", err)
	}
	return u, nil
}

// AgentReadyV1 reads a live v1alpha3 Agent's status: ready when its Ready condition is True, with
// the runtime revision kagent compiled. Otherwise the message explains the wait, quoting kagent's
// first False condition (ActorTemplatePending while the golden snapshot builds, ResolvedRefs or
// Compatible failures before it).
func AgentReadyV1(u *unstructured.Unstructured) (ready bool, revision string, message string) {
	revision, _, _ = unstructured.NestedString(u.Object, "status", "latestSuccessfulRevision")
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	var firstFalse string
	for _, c := range conditions {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		status, _ := cm[jsonKeyStatus].(string)
		reason, _ := cm["reason"].(string)
		msg, _ := cm["message"].(string)
		if cm[jsonKeyType] == conditionReady {
			if status == "True" {
				return true, revision, ""
			}
			if reason != "" {
				return false, revision, reason + ": " + msg
			}
		}
		if status == "False" && firstFalse == "" {
			firstFalse = fmt.Sprintf("%v %s: %s", cm[jsonKeyType], reason, msg)
		}
	}
	if firstFalse != "" {
		return false, revision, firstFalse
	}
	return false, revision, "Agent " + u.GetName() + " has no Ready condition yet (the kagent controller has not compiled it)"
}
