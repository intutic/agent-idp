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

// Package sandbox builds and reads kubernetes-sigs/agent-sandbox v1beta1 objects
// (SandboxTemplate, SandboxWarmPool, SandboxClaim) as unstructured values — never as typed
// structs from the upstream Go module — for the same SSA-discipline reason pkg/kagent does
// (see that package's doc comment): a typed struct's zero-valued optional fields would
// claim ownership of fields agent-sandbox's own controller manages and fight its defaulting
// forever.
//
// Verified empirically against the real v0.5.5 API (extensions.agents.x-k8s.io/v1beta1, Go
// source read from github.com/kubernetes-sigs/agent-sandbox @ v0.5.5, Aug 2026) — several
// corrections against the implementation plan's original assumptions:
//
//  1. SandboxClaim.spec has NO direct SandboxTemplateRef in v1beta1 (that's a v1alpha1-only
//     field) — every claim MUST go through a warmPoolRef, even for a "cold" single-replica
//     pool. There is no template-only claim path.
//  2. SandboxClaim.spec.env forces that specific claim to cold-start (skip adopting a
//     pre-warmed Sandbox, spin up a fresh one from the pool's own template instead) — env
//     does NOT change which image runs, only whether an idle warm Sandbox gets adopted. This
//     is why a per-agent WarmPool (this adapter's cold-start fallback) is still just a
//     WarmPool, not some other mechanism: setting Replicas=0 means every claim against it is
//     inherently a fresh cold-create, whether or not spec.env is set.
//  3. TTL lives on SandboxClaim.spec.lifecycle.shutdownTime/shutdownPolicy, NOT on the
//     underlying Sandbox's own shutdownTime — the claim controller enforces claim-level
//     expiry by deleting the Sandbox when the claim's deadline passes; the Sandbox's own
//     lifecycle fields are a separate, lower-level mechanism this adapter never touches
//     directly. This resolves the plan's top risk ("shutdownTime mutability") — we only ever
//     mutate a field on an object we own outright via SSA, which is unremarkable.
//  4. SandboxTemplate.spec.networkPolicy (Managed mode, the default) means agent-sandbox's
//     own controller creates and owns the actual NetworkPolicy object for every Sandbox
//     spawned from that template — this adapter only needs to embed the desired
//     ingress/egress rule *lists* (a restricted subset of corev1/networking.k8s.io's
//     NetworkPolicySpec: no podSelector/policyTypes, which the controller manages itself).
//     There is no separate NetworkPolicy object for this operator to build, own, or garbage
//     collect for sandboxed workloads.
package sandbox

import "k8s.io/apimachinery/pkg/runtime/schema"

// Group is the agent-sandbox extensions CRD API group (SandboxTemplate, SandboxWarmPool,
// SandboxClaim). The core Sandbox kind lives in a different group (agents.x-k8s.io) but
// this adapter never builds one directly — SandboxClaim's controller creates it.
const Group = "extensions.agents.x-k8s.io"

// SandboxGroup is the core agent-sandbox CRD API group (Sandbox only), read-only from this
// adapter's perspective (to fetch status.serviceFQDN once a claim adopts one).
const SandboxGroup = "agents.x-k8s.io"

// Version is the storage/served version this adapter targets: v1beta1, the only one agent-sandbox
// serves since v1.0 (pin AGENT_SANDBOX_VERSION).
const Version = "v1beta1"

// GVKs for the kinds this adapter builds or reads.
var (
	SandboxTemplateGVK = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "SandboxTemplate"}
	SandboxWarmPoolGVK = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "SandboxWarmPool"}
	SandboxClaimGVK    = schema.GroupVersionKind{Group: Group, Version: Version, Kind: "SandboxClaim"}
	SandboxGVK         = schema.GroupVersionKind{Group: SandboxGroup, Version: Version, Kind: "Sandbox"}
)

// conditionReady is the status condition type both SandboxClaim and Sandbox report
// ("Ready", per v1beta1.SandboxConditionReady in the upstream Go source).
const conditionReady = "Ready"

// jsonKeyType/jsonKeyStatus mirror pkg/kagent's constants of the same name for reading
// status.conditions[] off unstructured objects. jsonKeyName is the "name" key shared by
// every *Ref object this adapter builds (warmPoolRef.name, sandboxTemplateRef.name).
const (
	jsonKeyType   = "type"
	jsonKeyStatus = "status"
	jsonKeyName   = "name"
)
