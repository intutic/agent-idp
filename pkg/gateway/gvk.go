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

// Package gateway builds agentgateway.dev and Gateway API objects (M15) as unstructured
// values — never as typed structs from an upstream Go package — the same SSA discipline
// pkg/kagent documents: a typed struct's zero-valued optional fields would serialize into
// our apply patch and claim ownership of fields agentgateway's own controller manages.
//
// GOTCHA (found live, kind, Aug 2026): agentgateway's native "a2a" AgentgatewayBackend type
// (spec.a2a{host,port}) fetches .well-known/agent-card.json relative to that host:port's
// OWN root and requires the returned card to carry a "url" (or "supportedInterfaces")
// field for its agent-card rewrite-to-gateway feature — routing it at kagent-controller's
// shared, path-prefixed A2A gateway (http://kagent-controller:8083/api/a2a/<ns>/<name>/)
// fails with "processing failed: agent card invalid JSON" (the backend has no path
// concept, so the gateway fetches kagent-controller's OWN root card, not the per-agent
// one). The fix verified live: point the AgentgatewayBackend directly at the AGENT'S OWN
// per-agent Service instead (kagent.AgentName(ma)'s Service for kagent-routed agents,
// sandbox.SandboxServiceFQDN for sandboxed ones) — both already exist per-agent at a fixed
// root path, matching the a2a backend type's assumption, and BuildA2ARoute's URLRewrite
// filter strips this package's per-agent gateway path down to "/" before forwarding so the
// backend never sees it. See pkg/harness/a2aserver (M15.4) for why the served card must
// include a "url" field for this to actually work end to end.
package gateway

import "k8s.io/apimachinery/pkg/runtime/schema"

// Group is the agentgateway CRD API group.
const Group = "agentgateway.dev"

// PodLabelGatewayName is the Gateway API deployer label agentgateway stamps on the per-Gateway
// proxy pods it runs in the Gateway's namespace (value: the Gateway's name). It is the pod
// identity a sandboxed harness's NetworkPolicy admits ingress from — see
// pkg/sandbox.BuildNetworkPolicy.
const PodLabelGatewayName = "gateway.networking.k8s.io/gateway-name"

// Version is the storage/served version this adapter targets (agentgateway v1.5.0 pin).
const Version = "v1alpha1"

// GVKs for the agentgateway.dev kinds this adapter builds.
const kindAgentgatewayBackend = "AgentgatewayBackend"

var AgentgatewayBackendGVK = schema.GroupVersionKind{Group: Group, Version: Version, Kind: kindAgentgatewayBackend}
var AgentgatewayPolicyGVK = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "AgentgatewayPolicy"}

// Gateway API group/version this adapter builds HTTPRoute objects against — a separate
// upstream project (k8s-sigs/gateway-api) agentgateway implements, not something it
// bundles its own types for.
const (
	GatewayAPIGroup   = "gateway.networking.k8s.io"
	GatewayAPIVersion = "v1"
)

var HTTPRouteGVK = schema.GroupVersionKind{Group: GatewayAPIGroup, Version: GatewayAPIVersion, Kind: "HTTPRoute"}

// conditionAccepted mirrors both AgentgatewayBackend's and HTTPRoute's Accepted condition
// type — read by callers checking whether the control plane has processed an object.
const conditionAccepted = "Accepted"
