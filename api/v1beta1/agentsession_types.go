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

package v1beta1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// AgentSessionSpec defines the desired state of AgentSession — an ephemeral, live agent
// session binding a sandbox claim and runtime, with aggregated usage counters in status.
type AgentSessionSpec struct {
	// agentRef names the owning ManagedAgent.
	// +required
	AgentRef string `json:"agentRef"`

	// There is deliberately no sandboxRef here. One existed from M0 to 2026-09-22, described
	// as "the bound SandboxClaim, once one has been assigned", and no code path ever
	// assigned it: every session of an agent runs in the agent's single SandboxClaim. A field
	// that promises a binding that never happens is worse than no field. Per-session claims
	// are planned as an opt-in (ManagedAgent.spec.sandbox.scope: session), and when they land
	// the observed claim belongs in status, not spec — see
	// docs/roadmap/trigger-gated-evaluation.md.

	// contextId is the A2A protocol's context identifier (params.message.contextId) this
	// session was minted for — M15's gateway session broker mints exactly one AgentSession
	// per first-seen (agentRef, contextId) pair (see pkg/gatewayextproc's package doc and
	// D14), generating a new contextId when the client didn't supply one (per the A2A spec:
	// an agent MAY generate one and MUST return it in the response). Immutable once set —
	// this field is this object's whole identity, not a value that changes in place.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="contextId is immutable"
	// +optional
	ContextID string `json:"contextId,omitempty"`
}

// AgentSessionUsage aggregates metered usage for this session. Populated by the metering
// pipeline's aggregator (session-metering controller + usage-ingest rollup); this is the
// only usage surface exposed via the Kubernetes API — raw UsageEvents live in Postgres,
// not as CRDs (they are high-volume, append-only time-series; etcd is the wrong store).
type AgentSessionUsage struct {
	// tokensIn is the cumulative input token count.
	// +optional
	TokensIn int64 `json:"tokensIn,omitempty"`
	// tokensOut is the cumulative output token count.
	// +optional
	TokensOut int64 `json:"tokensOut,omitempty"`
	// usdCost is the cumulative estimated spend attributed to this session.
	// +optional
	USDCost *resource.Quantity `json:"usdCost,omitempty"`
	// sandboxSeconds is the cumulative sandbox wall-clock time attributed to this session.
	// +optional
	SandboxSeconds int64 `json:"sandboxSeconds,omitempty"`
	// lastEventTime is the timestamp of the most recent usage event rolled up.
	// +optional
	LastEventTime *metav1.Time `json:"lastEventTime,omitempty"`
}

// AgentSessionStatus defines the observed state of AgentSession.
type AgentSessionStatus struct {
	// phase is the coarse-grained session lifecycle phase.
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// sandboxID is the bound Sandbox's name, once claimed.
	// +optional
	SandboxID string `json:"sandboxID,omitempty"`

	// startedAt records when this session began.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// endedAt records when this session ended, once terminal.
	// +optional
	EndedAt *metav1.Time `json:"endedAt,omitempty"`

	// usage aggregates metered token/cost/sandbox usage for this session.
	// +optional
	Usage AgentSessionUsage `json:"usage,omitzero"`

	// conditions represent the current state of the AgentSession resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Agent",type=string,JSONPath=`.spec.agentRef`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Started",type=date,JSONPath=`.status.startedAt`

// AgentSession is the Schema for the agentsessions API
type AgentSession struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of AgentSession
	// +required
	Spec AgentSessionSpec `json:"spec"`

	// status defines the observed state of AgentSession
	// +optional
	Status AgentSessionStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// AgentSessionList contains a list of AgentSession
type AgentSessionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []AgentSession `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &AgentSession{}, &AgentSessionList{})
		return nil
	})
}
