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

// Package kagent builds and reads kagent.dev/v1alpha2 objects (Agent, ModelConfig) as
// unstructured values — never as typed structs from an upstream Go package — per the
// implementation plan's SSA discipline: a typed struct's zero-valued optional fields would
// serialize into our apply patch and claim ownership of fields kagent's own controller
// manages, fighting its defaulting forever. Every builder here emits only the fields this
// operator actually sets.
//
// Verified empirically against a live kagent v0.9.12 install (kind, Aug 2026): a
// Declarative Agent gets its own Deployment + Service (named after the Agent) created by
// kagent's controller, but invocation goes through the shared kagent-controller's A2A
// gateway — POST http://<kagent-controller-svc>:8083/api/a2a/<namespace>/<agent-name> with
// a JSON-RPC 2.0 "message/send" body — not the per-agent Service directly.
package kagent

import "k8s.io/apimachinery/pkg/runtime/schema"

// Group is the kagent CRD API group.
const Group = "kagent.dev"

// Version is the storage/served version this adapter targets (v0.9.12 pin).
const Version = "v1alpha2"

// GVKs for the kinds this adapter builds.
var (
	AgentGVK       = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "Agent"}
	AgentListGVK   = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "AgentList"}
	ModelConfigGVK = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "ModelConfig"}
	// RemoteMCPServerGVK is kagent's resource for registering an external MCP server as a
	// tool source (M13) — ToolBindingReconciler SSA-applies these on behalf of
	// ToolBinding.spec.toolRef.kind == "RemoteMCPServer".
	RemoteMCPServerGVK = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "RemoteMCPServer"}
)

// DefaultNamespace is where this adapter expects kagent's own control-plane components
// (specifically kagent-controller, whose A2A gateway every invocation goes through) to be
// installed. Matches the hack/kind/bootstrap.sh convention; becomes a Helm value once the
// chart lands (M11) rather than a hardcoded constant everywhere in the codebase.
const DefaultNamespace = "kagent"

// ControllerServiceName is the Service name fronting kagent's A2A gateway.
const ControllerServiceName = "kagent-controller"

// ControllerPort is the port kagent-controller's A2A gateway listens on.
const ControllerPort = 8083

// kagent's own Agent.spec.type wire values — coincidentally spelled the same as (but
// semantically distinct from) our ManagedAgent.spec.harness.type values in api/v1alpha1.
const (
	agentTypeDeclarative = "Declarative"
	agentTypeBYO         = "BYO"
)

// kagent's standard condition types, present on both Agent and ModelConfig objects.
const (
	conditionAccepted = "Accepted"
	conditionReady    = "Ready"
)

// jsonKeyType/jsonKeyStatus are the "type"/"status" map keys used both in the spec we
// build (Agent.spec.type) and when reading back status.conditions[] off unstructured
// objects.
const (
	jsonKeyType   = "type"
	jsonKeyStatus = "status"
)
