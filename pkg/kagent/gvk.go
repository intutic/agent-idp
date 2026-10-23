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

// Package kagent builds and reads kagent 1.0 objects (api.kagent.dev/v1alpha3: Agent,
// AgentTemplate, Harness, ModelConfig, RemoteMCPServer) as unstructured values, never as typed
// structs from an upstream Go package, per the implementation plan's SSA discipline: a typed
// struct's zero-valued optional fields would serialize into our apply patch and claim ownership
// of fields kagent's own controller manages, fighting its defaulting forever. Every builder here
// emits only the fields this operator actually sets.
package kagent

// GroupV1 is kagent 1.0's CRD API group (kagent renamed kagent.dev to api.kagent.dev in
// 1.0.0-alpha5, keeping the version v1alpha3).
const GroupV1 = "api.kagent.dev"

// DefaultNamespace is where this adapter expects kagent's own control-plane components
// (specifically kagent-controller) to be installed. Matches the hack/kind/bootstrap.sh convention; becomes a Helm value once the
// chart lands (M11) rather than a hardcoded constant everywhere in the codebase.
const DefaultNamespace = "kagent"

// ControllerServiceName is the kagent controller's Service.
const ControllerServiceName = "kagent-controller"

// ControllerPort is the kagent controller's gRPC port.
const ControllerPort = 8083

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
