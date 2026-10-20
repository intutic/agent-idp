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

// AgentCardSpec defines the desired state of AgentCard (M22) — the one field a card has.
// Everything else is projected into status by AgentCardReconciler from the live objects that
// describe the agent (ManagedAgent, ToolBindings, MemoryBindings, policies, workflows,
// metering).
type AgentCardSpec struct {
	// agentRef names the ManagedAgent (in this namespace) this card describes. Immutable, and
	// must equal metadata.name — together these make "exactly one card per agent" a property
	// of the API rather than of a controller's good behavior.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="agentRef is immutable"
	// +kubebuilder:validation:MinLength=1
	// +required
	AgentRef string `json:"agentRef"`
}

// AgentCardOwner is the agent's organizational owner.
type AgentCardOwner struct {
	// tenant is the owning Tenant (ManagedAgent.spec.tenantRef, else the namespace Workspace's
	// tenantRef).
	// +optional
	Tenant string `json:"tenant,omitempty"`
	// workspace is the Workspace bound to the agent's namespace, if any.
	// +optional
	Workspace string `json:"workspace,omitempty"`
}

// AgentCardCapability is one tool the agent declares (ManagedAgent.spec.tools), enriched with
// its ToolBinding's live state when it has one.
type AgentCardCapability struct {
	// name is the tool's name in the agent's toolset.
	Name string `json:"name"`
	// kind is the tool resource kind (RemoteMCPServer, MCPServer, Service).
	Kind string `json:"kind"`
	// toolNames restricts which tools the server contributes; empty means all.
	// +optional
	ToolNames []string `json:"toolNames,omitempty"`
	// toolBindingRef names the ToolBinding brokering this tool's access, if any.
	// +optional
	ToolBindingRef string `json:"toolBindingRef,omitempty"`
	// credentialSource is the binding's credential source (secret, external, spiffe).
	// +optional
	CredentialSource string `json:"credentialSource,omitempty"`
	// bound reports whether the tool is usable: true for a tool with no binding, else the
	// binding's Bound condition.
	Bound bool `json:"bound"`
}

// AgentCardMemory is one MemoryBinding attached to the agent.
type AgentCardMemory struct {
	// name is the MemoryBinding's name.
	Name string `json:"name"`
	// scope is the binding's memory scope.
	Scope string `json:"scope"`
	// memoryClass is the binding's MemoryClass.
	MemoryClass string `json:"memoryClass"`
	// ready mirrors the binding's Ready condition.
	Ready bool `json:"ready"`
}

// AgentCardPolicies names the policy objects governing the agent. Empty means none applies.
type AgentCardPolicies struct {
	// guardrail is the resolved GuardrailPolicy.
	// +optional
	Guardrail string `json:"guardrail,omitempty"`
	// provider is the ProviderPolicy reached through the agent's ModelRoute.
	// +optional
	Provider string `json:"provider,omitempty"`
	// telemetry is the TelemetryPolicy in effect (explicit ref, else the namespace default).
	// +optional
	Telemetry string `json:"telemetry,omitempty"`
}

// AgentCardPermissions summarizes what the agent is declared to be allowed to do. It reflects
// declared configuration; whether each control is actually enforced for this agent's harness
// type is reported by the ManagedAgent's own GuardrailReady/SandboxReady conditions.
type AgentCardPermissions struct {
	// sandboxed reports whether the harness runs in an agent-sandbox Sandbox.
	Sandboxed bool `json:"sandboxed"`
	// egressDefault is the tool-call egress default ("deny" or "allow"); "allow" when no
	// GuardrailPolicy applies.
	EgressDefault string `json:"egressDefault"`
	// egressAllow lists explicitly permitted egress FQDN patterns.
	// +optional
	EgressAllow []string `json:"egressAllow,omitempty"`
	// dlp is the data-loss-prevention coverage: none, secrets, pii, or secrets+pii.
	DLP string `json:"dlp"`
	// promptInjection reports whether prompt-injection scanning is enabled.
	PromptInjection bool `json:"promptInjection"`
	// modelProviders lists the model providers the agent may call.
	// +optional
	ModelProviders []string `json:"modelProviders,omitempty"`
}

// AgentCardDependency is an upstream agent whose output feeds this agent in an AgentWorkflow.
type AgentCardDependency struct {
	// agentRef is the upstream ManagedAgent.
	AgentRef string `json:"agentRef"`
	// workflow is the AgentWorkflow containing the edge.
	Workflow string `json:"workflow"`
	// step is this agent's step that depends on agentRef's step.
	Step string `json:"step"`
}

// AgentCardRemote is the part of an External agent's own A2A card the platform's card serves:
// its skills, and the A2A versions it answers (the gateway forwards; it translates nothing for
// an agent it does not run).
type AgentCardRemote struct {
	// url is where the card was read.
	URL string `json:"url"`
	// name and description are the card's own.
	// +optional
	Name string `json:"name,omitempty"`
	// +optional
	Description string `json:"description,omitempty"`
	// skills are the card's skills.
	// +optional
	Skills []AgentCardSkill `json:"skills,omitempty"`
	// protocolVersions are the A2A versions the card advertises over JSON-RPC ("1.0", "0.3").
	// +optional
	ProtocolVersions []string `json:"protocolVersions,omitempty"`
	// streaming is the card's capabilities.streaming.
	// +optional
	Streaming bool `json:"streaming,omitempty"`
	// fetchedAt is when the card was last read successfully, for agentGeneration.
	// +optional
	FetchedAt *metav1.Time `json:"fetchedAt,omitempty"`
	// agentGeneration is the ManagedAgent generation the card was read for: a changed spec
	// (another URL, credential or CA) reads it again at once.
	// +optional
	AgentGeneration int64 `json:"agentGeneration,omitempty"`
}

// AgentCardSkill is one A2A skill an External agent's card declares.
type AgentCardSkill struct {
	// id is the skill's id.
	ID string `json:"id"`
	// name is the skill's display name.
	// +optional
	Name string `json:"name,omitempty"`
	// description is the skill's description.
	// +optional
	Description string `json:"description,omitempty"`
	// tags are the skill's tags.
	// +optional
	Tags []string `json:"tags,omitempty"`
}

// AgentCardStatus is the projected digital twin of one agent.
type AgentCardStatus struct {
	// owner is the agent's tenant/workspace.
	// +optional
	Owner AgentCardOwner `json:"owner,omitzero"`
	// purpose is ManagedAgent.spec.purpose.
	// +optional
	Purpose string `json:"purpose,omitempty"`
	// endpoint is the agent's invocation URL (ManagedAgent.status.endpoint).
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// capabilities lists the agent's tools.
	// +optional
	Capabilities []AgentCardCapability `json:"capabilities,omitempty"`
	// memoryBindings lists the agent's MemoryBindings.
	// +optional
	MemoryBindings []AgentCardMemory `json:"memoryBindings,omitempty"`
	// policies names the policies governing the agent.
	// +optional
	Policies AgentCardPolicies `json:"policies,omitzero"`
	// permissionsSummary summarizes the agent's declared permissions.
	// +optional
	PermissionsSummary AgentCardPermissions `json:"permissionsSummary,omitzero"`
	// costToDateUSD is the agent's all-time billed model spend from metering, to the
	// micro-dollar. Omitted when metering is unreachable.
	// +optional
	CostToDateUSD *resource.Quantity `json:"costToDateUSD,omitempty"`
	// riskScore is 0 (lowest) to 100 — see pkg/agentcard.RiskScore for the formula.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	RiskScore int32 `json:"riskScore,omitempty"`
	// riskFactors explains riskScore, one entry per contributing factor.
	// +optional
	RiskFactors []string `json:"riskFactors,omitempty"`
	// dependencies lists upstream agents from AgentWorkflow step edges.
	// +optional
	Dependencies []AgentCardDependency `json:"dependencies,omitempty"`
	// agentGeneration is the ManagedAgent metadata.generation this projection read — served
	// as the A2A card's version, so the version moves exactly when the agent's spec does.
	// +optional
	AgentGeneration int64 `json:"agentGeneration,omitempty"`
	// currentState is the ManagedAgent's phase.
	// +optional
	CurrentState Phase `json:"currentState,omitempty"`
	// lastRefreshed is when this projection was last computed.
	// +optional
	LastRefreshed *metav1.Time `json:"lastRefreshed,omitempty"`
	// remote is what an External agent's own card says, read from the agent by the operator
	// (every 10 minutes, and whenever the agent changes). Unset for agents the platform runs.
	// +optional
	Remote *AgentCardRemote `json:"remote,omitempty"`
	// conditions: Projected (Refreshed / PartialData / AgentNotFound), and for an External
	// agent RemoteCardFetched (Fetched / FetchFailed).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=acard
// +kubebuilder:validation:XValidation:rule="self.spec.agentRef == self.metadata.name",message="an AgentCard must be named after the ManagedAgent it describes"
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.status.currentState`
// +kubebuilder:printcolumn:name="Risk",type=integer,JSONPath=`.status.riskScore`
// +kubebuilder:printcolumn:name="Cost",type=string,JSONPath=`.status.costToDateUSD`
// +kubebuilder:printcolumn:name="Refreshed",type=date,JSONPath=`.status.lastRefreshed`

// AgentCard is the Schema for the agentcards API — one per ManagedAgent, created and owned by
// the ManagedAgent reconciler, projected by AgentCardReconciler, and served by the gateway as
// the agent's A2A discovery document.
type AgentCard struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of AgentCard
	// +required
	Spec AgentCardSpec `json:"spec"`

	// status defines the observed state of AgentCard
	// +optional
	Status AgentCardStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// AgentCardList contains a list of AgentCard
type AgentCardList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []AgentCard `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &AgentCard{}, &AgentCardList{})
		return nil
	})
}
