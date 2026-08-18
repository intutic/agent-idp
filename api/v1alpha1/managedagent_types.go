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

package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// HarnessSpec declares which agent harness runs inside the ManagedAgent and how it is
// packaged. "Declarative" and "Custom" map to a kagent Agent (Declarative or BYO type,
// respectively); every other catalog value runs as our own harness container image,
// either inside an agent-sandbox Sandbox (default) or as a kagent BYO Agent — see the
// harness sub-reconciler (M4/M5) for the mapping. kagent's own AgentHarness CRD is not
// used: its backend enum (openclaw|nemoclaw|hermes) is closed and cannot host this catalog.
//
// +kubebuilder:validation:XValidation:rule="self.type != 'Custom' || has(self.image)",message="image is required when harness.type is Custom"
type HarnessSpec struct {
	// type selects the harness. Declarative and Custom map to a kagent Agent; the
	// remaining catalog values run as first-party harness images (sandboxed by default).
	// +kubebuilder:validation:Enum=Declarative;OpenHands;SWEAgent;ClaudeCode;Goose;Aider;LangGraph;CrewAI;AutoGen;GoogleADK;MSAgentFramework;Custom
	// +required
	Type string `json:"type"`

	// image overrides the harness container image. Required when type is Custom;
	// ignored for catalog types, which resolve to a platform-built image.
	// +optional
	Image string `json:"image,omitempty"`

	// systemMessage is the harness's system/instruction prompt.
	// +optional
	SystemMessage string `json:"systemMessage,omitempty"`

	// command overrides the harness container's entrypoint, when supported.
	// +optional
	Command []string `json:"command,omitempty"`
}

// ModelSpec selects and configures the model backend a ManagedAgent talks to.
//
// +kubebuilder:validation:XValidation:rule="self.backend != 'ExternalAPI' || has(self.provider)",message="provider required when backend is ExternalAPI"
// +kubebuilder:validation:XValidation:rule="!(self.backend in ['VLLM','SGLang']) || has(self.hardware)",message="hardware required for self-hosted GPU backends"
type ModelSpec struct {
	// backend selects how this agent's model requests are served.
	// +kubebuilder:validation:Enum=ExternalAPI;VLLM;SGLang;Ollama
	// +required
	Backend string `json:"backend"`

	// provider identifies the model provider for ExternalAPI backends (e.g. "anthropic",
	// "openai", "deepseek"). Validated against the resolved ProviderPolicy at admission
	// and re-validated at runtime by the provider router.
	// +optional
	Provider string `json:"provider,omitempty"`

	// model is the model identifier (provider-specific name, or the ModelPool's
	// spec.baseModel for self-hosted backends).
	// +optional
	Model string `json:"model,omitempty"`

	// modelRouteRef optionally names a ModelRoute providing preference order, budget,
	// and failover configuration for this agent's requests.
	// +optional
	ModelRouteRef string `json:"modelRouteRef,omitempty"`

	// modelPoolRef optionally pins this agent to a specific, pre-existing ModelPool
	// instead of letting the model sub-reconciler resolve/create one implicitly.
	// +optional
	ModelPoolRef string `json:"modelPoolRef,omitempty"`

	// hardware configures the accelerator profile for self-hosted (VLLM/SGLang) backends.
	// +optional
	Hardware *HardwareSpec `json:"hardware,omitempty"`

	// modelArtifactRef references a provenance-verified, license-gated ModelArtifact to
	// serve, for self-hosted backends.
	// +optional
	ModelArtifactRef string `json:"modelArtifactRef,omitempty"`

	// loraAdapters lists per-tenant LoRA adapters to multiplex onto the base model.
	// +optional
	LoraAdapters []LoraAdapterRef `json:"loraAdapters,omitempty"`

	// quantization selects a quantization/precision profile for self-hosted serving.
	// +kubebuilder:validation:Enum=none;gguf;awq;gptq;fp8;int8;int4;unsloth-dynamic
	// +kubebuilder:default=none
	// +optional
	Quantization string `json:"quantization,omitempty"`

	// scaleToZero allows the serving replica(s) backing this agent to scale to zero when
	// idle. Self-hosted backends only; ExternalAPI requests are always available.
	// +kubebuilder:default=true
	// +optional
	ScaleToZero bool `json:"scaleToZero,omitempty"`

	// apiKeySecret names a Secret (in this namespace) holding a provider API key,
	// materialized by an external secret manager. Never mounted into the sandbox trust
	// boundary — only the guardian sidecar or the router reads it.
	// +optional
	APIKeySecret string `json:"apiKeySecret,omitempty"`
}

// LoraAdapterRef names one LoRA adapter to load alongside a ModelPool's base model.
type LoraAdapterRef struct {
	// name is the adapter's request-time identifier (used as "<base>:<name>").
	// +required
	Name string `json:"name"`
	// uri optionally overrides the adapter's storage location directly.
	// +optional
	URI string `json:"uri,omitempty"`
	// artifactRef references a ModelArtifact of format "lora" providing this adapter.
	// +optional
	ArtifactRef string `json:"artifactRef,omitempty"`
}

// ToolSpec declares one tool binding available to the agent.
type ToolSpec struct {
	// name is the tool's local identifier within this agent's toolset.
	// +required
	Name string `json:"name"`
	// kind identifies the tool resource type.
	// +kubebuilder:validation:Enum=RemoteMCPServer;MCPServer;Service
	// +required
	Kind string `json:"kind"`
	// url is the tool endpoint, for Service-kind tools.
	// +optional
	URL string `json:"url,omitempty"`
	// toolBindingRef optionally names a ToolBinding brokering credentials for this tool.
	// +optional
	ToolBindingRef string `json:"toolBindingRef,omitempty"`

	// toolNames restricts which tools this server contributes to the agent; empty means
	// all tools the server exposes. Only meaningful for RemoteMCPServer/MCPServer kinds.
	// +optional
	ToolNames []string `json:"toolNames,omitempty"`
}

// SandboxSpec configures isolated execution for the agent's harness process.
type SandboxSpec struct {
	// enabled requests an agent-sandbox Sandbox as the harness's execution environment,
	// instead of running the harness directly inside a kagent-managed pod.
	// +kubebuilder:default=false
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// runtime selects the sandbox pod's RuntimeClass.
	// +kubebuilder:validation:Enum=gvisor;kata;firecracker;runc
	// +kubebuilder:default=gvisor
	// +optional
	Runtime string `json:"runtime,omitempty"`

	// warmPool names a shared SandboxWarmPool to claim from. When empty, the sandbox
	// sub-reconciler creates and owns a per-agent zero-replica pool (cold-start path).
	// +optional
	WarmPool string `json:"warmPool,omitempty"`

	// ttlSeconds is the idle duration after which the sandbox is shut down. Refreshed on
	// harness activity; see the platform.agentidp.io/last-activity annotation.
	// +kubebuilder:validation:Minimum=0
	// +optional
	TTLSeconds int32 `json:"ttlSeconds,omitempty"`
}

// GuardrailSpec configures (or overrides) the guardrail policy applied to this agent.
type GuardrailSpec struct {
	// policyRef names a GuardrailPolicy to apply; inline fields below override it.
	// +optional
	PolicyRef string `json:"policyRef,omitempty"`

	// egressAllowlist lists FQDN patterns permitted through the egress gateway for
	// tool-call traffic.
	// +optional
	EgressAllowlist []string `json:"egressAllowlist,omitempty"`

	// costCeilingUSD is the maximum estimated spend permitted for this agent's session
	// before the guardrail circuit breaker acts.
	// +optional
	CostCeilingUSD *resource.Quantity `json:"costCeilingUSD,omitempty"`

	// maxLoopIterations bounds the number of tool-call/model round-trips per session.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=50
	// +optional
	MaxLoopIterations int32 `json:"maxLoopIterations,omitempty"`

	// dlp selects the secret/PII data-loss-prevention provider.
	// +kubebuilder:validation:Enum=none;intutic;presidio
	// +kubebuilder:default=intutic
	// +optional
	DLP string `json:"dlp,omitempty"`

	// promptInjection selects the prompt-injection defense provider. Defaults to "none":
	// as of the MVP guardian shim, only the registry stub exists for intutic/nemo — full
	// inline enforcement is a post-MVP wiring milestone (see GuardrailPolicy).
	// +kubebuilder:validation:Enum=none;intutic;nemo
	// +kubebuilder:default=none
	// +optional
	PromptInjection string `json:"promptInjection,omitempty"`
}

// ManagedAgentSpec defines the desired state of ManagedAgent — the platform's single
// top-level abstraction fanning out to kagent, agent-sandbox, KubeRay/RayService, the
// guardian sidecar, and NetworkPolicy.
type ManagedAgentSpec struct {
	// replicas is the desired harness replica count. Never written by the operator
	// itself — only by users or the scale subresource (HPA/KEDA); hibernation is
	// expressed in child resources, not by rewriting this field.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// harness declares the agent harness to run.
	// +required
	Harness HarnessSpec `json:"harness"`

	// model selects and configures the model backend.
	// +required
	Model ModelSpec `json:"model"`

	// tools lists the tool bindings available to the agent.
	// +optional
	Tools []ToolSpec `json:"tools,omitempty"`

	// sandbox configures isolated execution for the harness.
	// +optional
	Sandbox SandboxSpec `json:"sandbox,omitempty"`

	// guardrails configures the guardrail policy applied to this agent.
	// +optional
	Guardrails GuardrailSpec `json:"guardrails,omitempty"`

	// pipelineBindingRef optionally names a PipelineBinding used to onboard/build the
	// referenced model artifacts on demand.
	// +optional
	PipelineBindingRef string `json:"pipelineBindingRef,omitempty"`

	// tenantRef names the owning Tenant. Inferred from the namespace's Workspace binding
	// by the defaulting webhook when unset.
	// +optional
	TenantRef string `json:"tenantRef,omitempty"`
}

// ManagedAgentStatus defines the observed state of ManagedAgent.
type ManagedAgentStatus struct {
	// phase is the coarse-grained lifecycle phase.
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// replicas mirrors the harness's current ready replica count (scale subresource).
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// selector is a label selector string over the harness's runtime pods, required by
	// the scale subresource for HPA/KEDA integration.
	// +optional
	Selector string `json:"selector,omitempty"`

	// observedGeneration is the .metadata.generation last fully reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// childResources lists the operator-owned resources fanned out from this ManagedAgent.
	// +optional
	ChildResources []ChildResourceStatus `json:"childResources,omitempty"`

	// endpoint is the resolved, in-cluster address at which this agent can be invoked.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// sandboxTTLDeadline mirrors the bound SandboxClaim's spec.lifecycle.shutdownTime, when
	// sandboxing is enabled. Drives the phase machine's Idle->Hibernated transition; unset
	// when sandboxing is disabled or no claim has bootstrapped a deadline yet.
	// +optional
	SandboxTTLDeadline *metav1.Time `json:"sandboxTTLDeadline,omitempty"`

	// conditions represent the current state of the ManagedAgent resource. See the
	// Condition* constants in common_types.go for the full taxonomy this operator emits.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.selector
// +kubebuilder:resource:shortName=ma
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Harness",type=string,JSONPath=`.spec.harness.type`
// +kubebuilder:printcolumn:name="Backend",type=string,JSONPath=`.spec.model.backend`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ManagedAgent is the Schema for the managedagents API
type ManagedAgent struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ManagedAgent
	// +required
	Spec ManagedAgentSpec `json:"spec"`

	// status defines the observed state of ManagedAgent
	// +optional
	Status ManagedAgentStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ManagedAgentList contains a list of ManagedAgent
type ManagedAgentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ManagedAgent `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ManagedAgent{}, &ManagedAgentList{})
		return nil
	})
}
