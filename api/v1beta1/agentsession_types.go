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
	"crypto/sha256"
	"encoding/hex"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// AgentSessionSpec defines the desired state of AgentSession — an ephemeral, live agent
// session binding a sandbox claim and runtime, with aggregated usage counters in status.
// +kubebuilder:validation:XValidation:rule="has(self.caller) == has(oldSelf.caller)",message="caller is set when the session is minted and never changes"
type AgentSessionSpec struct {
	// agentRef names the owning ManagedAgent.
	// +required
	AgentRef string `json:"agentRef"`

	// There is deliberately no sandboxRef here. One existed from M0 to 2026-09-22, described
	// as "the bound SandboxClaim, once one has been assigned", and no code path ever
	// assigned it. Per-session claims exist since M5b (ManagedAgent.spec.sandbox.scope:
	// session), and the observed claim lives in status — status.sandboxClaimRef,
	// status.sandboxID, status.endpoint — because the platform, not the author, decides it.

	// contextId is the A2A protocol's context identifier (params.message.contextId) this
	// session was minted for — M15's gateway session broker mints exactly one AgentSession
	// per first-seen (agentRef, contextId) pair (see pkg/gatewayextproc's package doc and
	// D14), generating a new contextId when the client didn't supply one (per the A2A spec:
	// an agent MAY generate one and MUST return it in the response). Immutable once set —
	// this field is this object's whole identity, not a value that changes in place.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="contextId is immutable"
	// +optional
	ContextID string `json:"contextId,omitempty"`

	// caller is the verified identity that opened this conversation through the gateway: the
	// issuer and subject of the JWT the gateway validated (P7, agentgateway.inboundAuth). The
	// conversation is the caller's: the gateway refuses a turn, or a task call, from anyone
	// else. Unset when the gateway authenticates no one (inboundAuth mode none).
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="caller is immutable"
	// +optional
	Caller *AgentSessionCaller `json:"caller,omitempty"`
}

// AgentSessionCaller is one JWT identity: the token's iss and sub claims.
type AgentSessionCaller struct {
	// issuer is the token's iss claim.
	// +kubebuilder:validation:MinLength=1
	// +required
	Issuer string `json:"issuer"`
	// subject is the token's sub claim (a service account's
	// system:serviceaccount:<namespace>:<name>, or a person's id at their identity provider).
	// +kubebuilder:validation:MinLength=1
	// +required
	Subject string `json:"subject"`
}

// AgentSessionName is the AgentSession the gateway mints for a conversation (agentName,
// contextID): deterministic, and bounded well under the 253-character name limit whatever the
// contextID's length (an arbitrary client-supplied string per the A2A spec).
func AgentSessionName(agentName, contextID string) string {
	sum := sha256.Sum256([]byte(contextID))
	return agentName + "-session-" + hex.EncodeToString(sum[:])[:12]
}

// String is "<subject> (<issuer>)", how decision logs and messages name a caller.
func (c *AgentSessionCaller) String() string {
	if c == nil {
		return ""
	}
	return c.Subject + " (" + c.Issuer + ")"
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
	// a2aCalls is how many A2A sends the gateway forwarded in this session.
	// +optional
	A2ACalls int64 `json:"a2aCalls,omitempty"`
	// lastEventTime is the timestamp of the most recent usage event rolled up.
	// +optional
	LastEventTime *metav1.Time `json:"lastEventTime,omitempty"`
}

// AgentSessionStatus defines the observed state of AgentSession.
type AgentSessionStatus struct {
	// activeTasks is how many of the session's tasks are running (the session router's
	// platform.agentidp.io/active-tasks annotation). A session with active tasks is never idle.
	// +optional
	ActiveTasks int32 `json:"activeTasks,omitempty"`

	// phase is the coarse-grained session lifecycle phase.
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// sandboxClaimRef names this session's own SandboxClaim, when the owning agent runs
	// with sandbox.scope=session (M5b). Empty for agent-scoped sandboxes, whose one claim is
	// the agent's. Kept after release, as history.
	// +optional
	SandboxClaimRef string `json:"sandboxClaimRef,omitempty"`

	// sandboxID is the bound Sandbox's name, once claimed.
	// +optional
	SandboxID string `json:"sandboxID,omitempty"`

	// liteLLMKeySecretRef names the Secret holding this session's own LiteLLM virtual key
	// (alias: the agent's alias + "+" + this session's name), on the kagent 1.0 path. The
	// gateway's session router sends it as the A2A bearer, kagent's ADK forwards it as the
	// model API key (ModelConfig.apiKeyPassthrough), and LiteLLM's spans then carry the
	// session in the key alias. Deleted, with the key, when the session ends.
	// +optional
	LiteLLMKeySecretRef string `json:"liteLLMKeySecretRef,omitempty"`

	// endpoint is where the gateway's session router sends this session's requests: the
	// session's own sandbox pod (http://<serviceFQDN>:8080) for sandbox.scope=session agents,
	// or the kagent controller's gRPC port (grpc://...:8083) for agents on kagent 1.0, where
	// the router bridges A2A JSON-RPC to gRPC against kagentInstanceID. Set once the runtime
	// is Ready; cleared when it is released.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// kagentInstanceID is the id of the kagent 1.0 Session this session is a conversation of
	// (agents rendered at api.kagent.dev/v1alpha3 only; kagent called it an AgentInstance before
	// 1.0.0-alpha5). A kagent Session's id is its A2A contextId, so the operator creates one per
	// AgentSession and deletes it when the session ends.
	// +optional
	KagentInstanceID string `json:"kagentInstanceID,omitempty"`

	// workerPool is the Agent Substrate WorkerPool the kagent session was created against: the
	// pool of the agent's SandboxClass at that moment. kagent keeps a session on that pool's
	// template after the agent moves to another class, so the namespace's Workspace keeps the pool
	// while a live session names it.
	// +optional
	WorkerPool string `json:"workerPool,omitempty"`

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
