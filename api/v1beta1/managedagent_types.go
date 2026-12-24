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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// HarnessSpec declares which agent harness runs inside the ManagedAgent and how it is
// packaged. Declarative is kagent's own runtime, configured from systemMessage, model and
// tools, with no image. Custom runs spec.harness.image. Every other value names a HarnessClass
// (case-insensitively: LangGraph runs the class langgraph), which supplies the image; the
// chart ships one per built-in framework and an installation can add its own. Custom and
// class harnesses are containers that speak the Agent Runtime Contract (docs/spec/agent-runtime-contract.md):
// sandboxed in agent-sandbox, or on kagent 1.0 as a byo Harness run through arc-kagent-bridge
// when sandbox.enabled is false. kagent's own Harness backends (claude, codex, openclaw, ...)
// are not used: they bypass the contract's model, session and tool wiring.
//
// External registers an A2A agent that runs off the platform (spec.harness.external): nothing
// is deployed, and the gateway fronts the agent's own URL — the platform's caller
// authentication, guardrails at the gateway, session ownership, metering and card apply to it.
//
// +kubebuilder:validation:XValidation:rule="self.type != 'Custom' || (has(self.image) && size(self.image) > 0)",message="image is required when harness.type is Custom"
// +kubebuilder:validation:XValidation:rule="(self.type == 'External') == (oldSelf.type == 'External')",message="an agent cannot become, or stop being, External: nothing of a platform-run agent carries over to one that runs elsewhere, or back; recreate it"
// +kubebuilder:validation:XValidation:rule="(self.type == 'External') == has(self.external)",message="harness.external is set exactly when harness.type is External"
// +kubebuilder:validation:XValidation:rule="self.type != 'External' || (!has(self.image) && !has(self.systemMessage) && !has(self.command) && !has(self.args) && !has(self.env) && !has(self.turnTimeoutSeconds))",message="an External harness runs off the platform: image, systemMessage, command, args, env and turnTimeoutSeconds do not apply"
// +kubebuilder:validation:XValidation:rule="self.type != 'Declarative' || !has(self.turnTimeoutSeconds)",message="turnTimeoutSeconds is for a harness that speaks the Agent Runtime Contract; a Declarative agent runs kagent's own runtime"
// +kubebuilder:validation:XValidation:rule="!has(self.env) || self.env.all(e, !e.name.startsWith('AGENTIDP_') && !e.name.startsWith('TOOL_') && !e.name.startsWith('INTUTIC_') && !(e.name.upperAscii() in ['HTTP_PROXY', 'HTTPS_PROXY', 'NO_PROXY']))",message="harness.env may not set a name the platform sets itself: any AGENTIDP_*, TOOL_* or INTUTIC_* name (Intutic's gates read those), or HTTP_PROXY, HTTPS_PROXY or NO_PROXY in either case"
type HarnessSpec struct {
	// type selects the harness: Declarative, Custom, or the name of a HarnessClass, matched
	// case-insensitively. The chart installs the built-in classes (hack/harness-catalog.yaml,
	// listed in docs/guides/harness-catalog.md); `kubectl get harnessclasses` lists a cluster's.
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9]*(-[A-Za-z0-9]+)*$`
	// +kubebuilder:validation:MaxLength=63
	// +required
	Type string `json:"type"`

	// image is the harness container image. Required when type is Custom, and refused for
	// every other type: a HarnessClass supplies its own, and a Declarative harness runs
	// kagent's.
	// +optional
	Image string `json:"image,omitempty"`

	// systemMessage is the harness's system/instruction prompt.
	// +optional
	SystemMessage string `json:"systemMessage,omitempty"`

	// command replaces the harness container's entrypoint, as a Pod container's command
	// does. Not for Declarative harnesses, which run kagent's own image.
	// +optional
	Command []string `json:"command,omitempty"`

	// args are the arguments to the entrypoint, as a Pod container's args are. Not for
	// Declarative harnesses.
	// +optional
	Args []string `json:"args,omitempty"`

	// env adds environment variables to the harness container, as literal values or from a
	// Secret or ConfigMap key. Names the platform sets itself are refused: any starting
	// AGENTIDP_ or TOOL_, and HTTP_PROXY, HTTPS_PROXY and NO_PROXY in either case. The same
	// rule guards a HarnessClass's defaults.env; keep the two in step.
	// Not for Declarative harnesses.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Env []HarnessEnvVar `json:"env,omitempty"`

	// turnTimeoutSeconds bounds one turn: a turn that runs longer fails, and the subprocesses it
	// started are stopped. Unset, a turn is bounded only by its sandbox's own lifetime. Passed
	// to the harness as AGENTIDP_TURN_TIMEOUT_SECONDS (Agent Runtime Contract v0.3).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=86400
	// +optional
	TurnTimeoutSeconds *int32 `json:"turnTimeoutSeconds,omitempty"`

	// external locates an agent that runs off the platform. Set exactly when type is External.
	// +optional
	External *ExternalHarness `json:"external,omitempty"`
}

// ExternalHarness is an A2A agent the platform fronts but does not run: the gateway forwards
// each authenticated caller's request to url over TLS, presenting the agent's own credential.
// The caller's token, and every x-agentidp-* header, stay at the gateway.
// +kubebuilder:validation:XValidation:rule="has(self.url) == has(oldSelf.url)",message="url can be neither added nor removed: recreate the agent"
type ExternalHarness struct {
	// url is the agent's A2A JSON-RPC endpoint, over https. Its card is read from
	// <url>.well-known/agent-card.json (a missing trailing slash is implied). Unset, the agent
	// is a client of the platform's models only (an application such as Puter): it gets a
	// key for spec.model, and no route, card or A2A endpoint.
	// +kubebuilder:validation:Pattern=`^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[^?#\s]*)?$`
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	URL string `json:"url,omitempty"`

	// auth is the credential the gateway presents to the agent. Unset sends none.
	// +optional
	Auth *ExternalAuth `json:"auth,omitempty"`

	// tls configures how the gateway verifies the agent's certificate. Unset trusts the
	// gateway's system roots and sends the URL's host as SNI.
	// +optional
	TLS *ExternalTLS `json:"tls,omitempty"`

	// residency is the jurisdiction the agent runs in and keeps its data in. An agent of a
	// Tenant with a residency must declare one that satisfies it: admission refuses it
	// otherwise, and the gateway stops routing to it if the Tenant's residency changes.
	// +kubebuilder:validation:Enum=US;EU;PRC;RU
	// +optional
	Residency string `json:"residency,omitempty"`
}

// ExternalAuth is the credential the gateway presents to an External agent: a bearer token,
// a client certificate, or both.
type ExternalAuth struct {
	// bearerTokenSecretRef selects a key of a Secret in the agent's namespace; the gateway
	// sends its value as Authorization: Bearer <value>.
	// +optional
	BearerTokenSecretRef *SecretKeyRef `json:"bearerTokenSecretRef,omitempty"`

	// clientCertificateSecretRef names a kubernetes.io/tls Secret in the agent's namespace
	// (tls.crt and tls.key) the gateway presents as its client certificate (mTLS).
	// +optional
	ClientCertificateSecretRef *LocalSecretRef `json:"clientCertificateSecretRef,omitempty"`
}

// ExternalTLS configures how the gateway verifies an External agent's server certificate.
type ExternalTLS struct {
	// caSecretRef names a Secret in the agent's namespace whose ca.crt is the CA bundle that
	// verifies the agent's certificate (a cert-manager Certificate's Secret has one), in
	// place of the gateway's system roots.
	// +optional
	CASecretRef *LocalSecretRef `json:"caSecretRef,omitempty"`

	// sni is the server name sent in the TLS handshake and verified against the certificate,
	// when it differs from the URL's host.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=253
	// +optional
	SNI string `json:"sni,omitempty"`
}

// SecretKeyRef selects one key of a Secret in the referring object's namespace.
type SecretKeyRef struct {
	// name is the Secret's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
	// key is the key within the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Key string `json:"key"`
}

// LocalSecretRef names a Secret in the referring object's namespace.
type LocalSecretRef struct {
	// name is the Secret's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
}

// HarnessEnvVar is an environment variable for a harness container: a literal value, or a key
// of a Secret or ConfigMap in the agent's namespace. Narrower than a Pod's EnvVar on purpose: a
// harness has no business reading its pod's field or resource values, and the bounded name is
// what lets the reserved-name rule on the list be checked within the API server's CEL budget.
// +kubebuilder:validation:XValidation:rule="!(has(self.value) && has(self.valueFrom))",message="set value or valueFrom, not both"
type HarnessEnvVar struct {
	// name is the variable's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +required
	Name string `json:"name"`

	// value is the variable's literal value.
	// +optional
	Value string `json:"value,omitempty"`

	// valueFrom reads the value from a Secret or ConfigMap key.
	// +optional
	ValueFrom *HarnessEnvVarSource `json:"valueFrom,omitempty"`
}

// HarnessEnvVarSource names the Secret or ConfigMap key a harness variable's value comes from.
// +kubebuilder:validation:XValidation:rule="has(self.secretKeyRef) != has(self.configMapKeyRef)",message="valueFrom names exactly one of secretKeyRef and configMapKeyRef"
type HarnessEnvVarSource struct {
	// secretKeyRef selects a key of a Secret in the agent's namespace.
	// +optional
	SecretKeyRef *corev1.SecretKeySelector `json:"secretKeyRef,omitempty"`

	// configMapKeyRef selects a key of a ConfigMap in the agent's namespace.
	// +optional
	ConfigMapKeyRef *corev1.ConfigMapKeySelector `json:"configMapKeyRef,omitempty"`
}

// EnvVar is the Pod EnvVar the variable renders as.
func (e HarnessEnvVar) EnvVar() corev1.EnvVar {
	v := corev1.EnvVar{Name: e.Name, Value: e.Value}
	if e.ValueFrom != nil {
		v.ValueFrom = &corev1.EnvVarSource{SecretKeyRef: e.ValueFrom.SecretKeyRef, ConfigMapKeyRef: e.ValueFrom.ConfigMapKeyRef}
	}
	return v
}

// ModelSpec selects and configures the model backend a ManagedAgent talks to.
//
// +kubebuilder:validation:XValidation:rule="self.backend != 'ExternalAPI' || has(self.provider)",message="provider required when backend is ExternalAPI"
// +kubebuilder:validation:XValidation:rule="!(self.backend in ['VLLM','SGLang','Ollama']) || has(self.modelPoolRef)",message="modelPoolRef required for self-hosted backends: name the ModelPool that serves this agent"
// +kubebuilder:validation:XValidation:rule="!has(self.objective) || has(self.modelPoolRef)",message="model.objective names one of the ModelPool's routing.objectives, so it needs modelPoolRef"
// +kubebuilder:validation:XValidation:rule="(self.backend == 'Vendor') == has(self.vendor)",message="model.vendor is set exactly when backend is Vendor"
type ModelSpec struct {
	// backend selects how this agent's model requests are served. Vendor: a model the vendor
	// hosts (model.vendor), which the harness calls through the agent's egress gateway.
	// +kubebuilder:validation:Enum=ExternalAPI;VLLM;SGLang;Ollama;Vendor
	// +required
	Backend string `json:"backend"`

	// provider identifies the model provider for ExternalAPI backends (e.g. "anthropic",
	// "openai", "deepseek"). Validated against the resolved ProviderPolicy at admission
	// and re-validated at runtime by the provider router.
	// +optional
	Provider string `json:"provider,omitempty"`

	// model is the model identifier for ExternalAPI backends (the provider's model name). A
	// self-hosted agent's model is its ModelPool's (modelPoolRef); this field is ignored there.
	// +optional
	Model string `json:"model,omitempty"`

	// modelRouteRef optionally names a ModelRoute providing preference order, budget,
	// and failover configuration for this agent's requests.
	// +optional
	ModelRouteRef string `json:"modelRouteRef,omitempty"`

	// modelPoolRef names the ModelPool (same namespace) that serves this agent. Required for
	// the self-hosted backends (VLLM, SGLang, Ollama), whose engine must match the pool's
	// spec.serving.engine; the agent's model calls go through the platform's router to the
	// pool's registered model (ModelPool.status.liteLLMModelName) and wait for the pool to
	// be Serving. Unused by ExternalAPI.
	// +optional
	ModelPoolRef string `json:"modelPoolRef,omitempty"`

	// objective names one of the ModelPool's routing.objectives: this agent's requests carry it,
	// and the pool's endpoint picker orders them by its priority when the pool is saturated.
	// Self-hosted backends only. The agent waits (ModelReady False, ModelPoolObjectiveNotFound)
	// until its pool declares the objective.
	// +kubebuilder:validation:MaxLength=40
	// +optional
	Objective string `json:"objective,omitempty"`

	// hardware restates the accelerator profile of the ModelPool that serves this agent. The pool's
	// spec.hardware is what runs; admission warns when this one differs from it.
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
	// A pointer so an explicit false survives typed-client round trips — see
	// GuardrailDLPSpec.Secrets for what a plain omitempty bool does here. nil means true.
	// +kubebuilder:default=true
	// +optional
	ScaleToZero *bool `json:"scaleToZero,omitempty"`

	// vendor names the vendor hosting the model, for backend Vendor, and the Secret with its
	// credential. The harness's class must list the vendor in capabilities.vendorModels.
	// +optional
	Vendor *ModelVendorSpec `json:"vendor,omitempty"`

	// apiKeySecret names a Secret (in this namespace) holding a provider API key,
	// materialized by an external secret manager. Never mounted into the sandbox trust
	// boundary — only the guardian sidecar or the router reads it.
	// +optional
	APIKeySecret string `json:"apiKeySecret,omitempty"`
}

// ModelVendorSpec is a vendor-hosted model's vendor and credential. The credential stays with the
// agent's egress gateway: the harness reaches the vendor through it, holding a placeholder, and
// the gateway, which terminates the vendor's TLS with a certificate authority of the agent's own,
// puts the real one on each request.
type ModelVendorSpec struct {
	// name is the vendor.
	// +kubebuilder:validation:Enum=anthropic;cursor;devin
	// +required
	Name string `json:"name"`

	// credentialSecretRef selects the Secret key (in this namespace) holding the vendor's API key.
	// +required
	CredentialSecretRef SecretKeyRef `json:"credentialSecretRef"`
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
	// kind identifies the tool resource type. UTCP is a tool provider described by a UTCP
	// manual (row 7): the harness gets the manual URL as TOOL_<NAME>_URL and
	// TOOL_<NAME>_PROTOCOL=utcp and calls the tools the manual describes; kagent's own
	// Declarative harness speaks MCP only, so a Declarative agent cannot carry a UTCP tool.
	// +kubebuilder:validation:Enum=RemoteMCPServer;MCPServer;Service;UTCP
	// +required
	Kind string `json:"kind"`
	// url is the tool endpoint, for Service-kind tools, or the manual URL for UTCP tools
	// without a toolBindingRef (the binding's manualURL wins when both are set).
	// +optional
	URL string `json:"url,omitempty"`
	// toolBindingRef optionally names a ToolBinding brokering credentials for this tool.
	// +optional
	ToolBindingRef string `json:"toolBindingRef,omitempty"`

	// toolNames restricts which of the server's (or manual's) tools the agent may use; empty
	// means all of them. kagent applies it for a Declarative agent; any other harness receives
	// it as TOOL_<NAME>_TOOLS and offers its model only those.
	// +optional
	ToolNames []string `json:"toolNames,omitempty"`
}

// SandboxScope is SandboxSpec.scope's type.
type SandboxScope string

const (
	// SandboxScopeAgent runs every session of the agent in one shared SandboxClaim — the
	// default, and the only behaviour before M5b.
	SandboxScopeAgent SandboxScope = "agent"
	// SandboxScopeSession gives every AgentSession its own SandboxClaim (M5b): sessions of
	// different principals never share a filesystem or a process tree. Requests reach the
	// session's own pod through the gateway's session router, and the claim's lifetime
	// follows the session's inactivity window.
	SandboxScopeSession SandboxScope = "session"
)

// SandboxHibernation is what happens to an agent-scoped sandbox when its idle TTL passes.
// +kubebuilder:validation:Enum=Delete;Suspend;Snapshot
type SandboxHibernation string

const (
	// SandboxHibernationDelete removes the Sandbox at the deadline; the next request cold-starts
	// a fresh filesystem.
	SandboxHibernationDelete SandboxHibernation = "Delete"
	// SandboxHibernationSuspend scales the Sandbox to zero and keeps its Service and workspace
	// volume; the next request through the gateway resumes it.
	SandboxHibernationSuspend SandboxHibernation = "Suspend"
	// SandboxHibernationSnapshot is Suspend that also keeps the process: the pod's memory and
	// root filesystem are checkpointed (GKE Pod Snapshots) before it is scaled to zero, and the
	// resumed pod is restored from the checkpoint instead of starting fresh.
	SandboxHibernationSnapshot SandboxHibernation = "Snapshot"
)

// SandboxWorkspace is a persistent volume the harness keeps across sandbox suspend/resume.
type SandboxWorkspace struct {
	// size is the volume's capacity. Fixed once the sandbox exists (agent-sandbox makes a
	// Sandbox's volume claims immutable); change it by recreating the agent.
	// +kubebuilder:validation:Required
	Size resource.Quantity `json:"size"`

	// storageClassName selects the StorageClass; empty takes the cluster default.
	// +optional
	StorageClassName *string `json:"storageClassName,omitempty"`

	// mountPath is where the harness container sees the volume.
	// +kubebuilder:default="/workspace"
	// +kubebuilder:validation:Pattern=`^/.+`
	// +optional
	MountPath string `json:"mountPath,omitempty"`
}

// SandboxSpec configures isolated execution for the agent's harness process.
// +kubebuilder:validation:XValidation:rule="!has(self.scope) || self.scope != 'session' || (has(self.enabled) && self.enabled)",message="sandbox.scope=session requires sandbox.enabled=true"
// +kubebuilder:validation:XValidation:rule="!has(self.hibernation) || self.hibernation == 'Delete' || !has(self.scope) || self.scope == 'agent'",message="sandbox.hibernation=Suspend or Snapshot applies to scope=agent; a session sandbox ends with its session"
// +kubebuilder:validation:XValidation:rule="!has(self.className) || !has(self.runtime) || self.runtime == 'gvisor'",message="sandbox.className picks the runtime: leave sandbox.runtime at its default (gvisor)"
// +kubebuilder:validation:XValidation:rule="!has(self.className) || !has(self.warmPool) || size(self.warmPool) == 0",message="sandbox.className applies to the agent's own pool; a shared warmPool runs its owner's runtime"
// +kubebuilder:validation:XValidation:rule="!has(self.resources) || (has(self.enabled) && self.enabled)",message="sandbox.resources sizes the agent's own sandbox: it needs sandbox.enabled=true"
type SandboxSpec struct {
	// className names the SandboxClass the harness runs in: its provider (agent-sandbox or
	// Agent Substrate) and that provider's runtime. Unset keeps sandbox.enabled and
	// sandbox.runtime deciding, as before SandboxClasses existed. An agent-sandbox class needs
	// sandbox.enabled; a substrate class runs through kagent 1.0, so it needs sandbox.enabled
	// false (a Declarative agent, or a byo harness). It cannot be added or removed, and may change
	// only to a class of the same provider on an agent without placement: on a substrate class,
	// new conversations start in the new class's pool and running ones finish in the old pool,
	// which is kept until they end.
	// +kubebuilder:validation:MaxLength=40
	// +optional
	ClassName string `json:"className,omitempty"`

	// enabled requests an agent-sandbox Sandbox as the harness's execution environment,
	// instead of running the harness directly inside a kagent-managed pod. Unset means
	// false, except on kagent 1.0, where admission turns it on for every harness but
	// Declarative. A pointer, so admission can tell unset from an explicit false.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// scope selects what one SandboxClaim serves: the whole agent (every session shares a
	// filesystem and process tree — fine for request-scoped harnesses) or one session
	// (isolation between principals of a multi-user agent, at the cost of one sandbox
	// start per new contextId; size warmReplicas accordingly). Only with enabled=true.
	// +kubebuilder:validation:Enum=agent;session
	// +kubebuilder:default=agent
	// +optional
	Scope SandboxScope `json:"scope,omitempty"`

	// warmReplicas sizes the per-agent warm pool the operator creates when warmPool is
	// empty: how many sandboxes to keep pre-started so a new claim adopts one instead of
	// cold-starting a pod. 0 (the default) is the cold-start path. Ignored with an explicit
	// warmPool, whose replicas belong to whoever owns that pool.
	// +kubebuilder:validation:Minimum=0
	// +optional
	WarmReplicas int32 `json:"warmReplicas,omitempty"`

	// runtime selects the sandbox pod's RuntimeClass.
	// +kubebuilder:validation:Enum=gvisor;kata;firecracker;runc
	// +kubebuilder:default=gvisor
	// +optional
	Runtime string `json:"runtime,omitempty"`

	// warmPool names a shared SandboxWarmPool to claim from. When empty, the sandbox
	// sub-reconciler creates and owns a per-agent zero-replica pool (cold-start path).
	// +optional
	WarmPool string `json:"warmPool,omitempty"`

	// ttlSeconds is the idle duration after which the sandbox is shut down. For scope=agent
	// the deadline is set once when the claim is created (status.sandboxTTLDeadline); for
	// scope=session it is anchored to the session's last activity (its last routed turn or
	// metered model call) and refreshed as the session stays active. Defaults to 1800 (30
	// minutes); 0 also means the default, never "never expire".
	// +kubebuilder:default=1800
	// +kubebuilder:validation:Minimum=0
	// +optional
	TTLSeconds int32 `json:"ttlSeconds,omitempty"`

	// hibernation decides what the idle deadline does to an agent-scoped sandbox. Delete
	// (the default) removes the Sandbox; the next request cold-starts a fresh filesystem.
	// Suspend keeps the Sandbox object, its Service and its workspace volume and scales the
	// pod to zero (agent-sandbox operatingMode=Suspended); the deadline then follows the
	// agent's last activity (ttlSeconds after the last routed turn or metered call), the
	// agent reports phase Hibernated, and the first request through the gateway resumes it
	// — that request is answered 503 with Retry-After until the sandbox is Ready again.
	// Snapshot is Suspend that keeps the running process too: at the deadline the pod's
	// memory and root filesystem are checkpointed to Cloud Storage (GKE Pod Snapshots, which
	// need GKE Sandbox — runtime gvisor — on a non-E2 node pool, and the chart's
	// sandboxSnapshots values), then the pod is scaled to zero; the resumed pod is restored
	// from the checkpoint, mid-conversation. The SandboxMemory condition reports what
	// happened: Snapshotted, Restored, ColdStarted (no Ready snapshot matched, so the pod
	// started fresh — a template change drops the agent's snapshots on purpose, because a
	// restored process keeps its old environment and so its old model, tools and system
	// message), SnapshotFailed, or SnapshotUnavailable (no Pod Snapshots on this cluster: the
	// agent suspends as with Suspend). The workspace volume is kept either way; snapshots
	// never include volumes.
	// +kubebuilder:default=Delete
	// +optional
	Hibernation SandboxHibernation `json:"hibernation,omitempty"`

	// resources are the harness container's requests and limits; its sidecars have their own. Unset
	// requests nothing, so the scheduler does not count the sandbox and no efficiency report can
	// size it. Needs sandbox.enabled and the per-agent pool (empty warmPool). A change replaces the
	// agent's sandboxes.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitzero"`

	// workspace mounts a persistent volume into the harness container, created with the
	// sandbox and deleted with the agent. With hibernation=Suspend it is what survives a
	// pause: files under mountPath are there when the sandbox resumes. Needs the per-agent
	// pool (empty warmPool): a shared pool's template mounts nothing.
	// +optional
	Workspace *SandboxWorkspace `json:"workspace,omitempty"`
}

// IsEnabled reports whether the harness runs in agent-sandbox. Unset is false.
func (s SandboxSpec) IsEnabled() bool {
	return s.Enabled != nil && *s.Enabled
}

// SuspendsOnIdle reports whether the agent-scoped sandbox is suspended, not deleted, at
// its idle deadline.
func (s SandboxSpec) SuspendsOnIdle() bool {
	return s.IsEnabled() && (s.Hibernation == SandboxHibernationSuspend || s.Hibernation == SandboxHibernationSnapshot) && !s.SessionScoped()
}

// SessionScoped reports whether every AgentSession of this agent gets its own SandboxClaim.
func (s SandboxSpec) SessionScoped() bool {
	return s.IsEnabled() && s.Scope == SandboxScopeSession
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

// TelemetrySpec configures per-agent telemetry policy resolution (M16/D17). Unlike
// GuardrailSpec.PolicyRef (a plain direct lookup, no fallback), an unset policyRef here
// falls back to the namespace's default TelemetryPolicy (spec.default=true), which in turn
// falls back to TelemetryReconciler's own hardcoded defaults when no TelemetryPolicy exists
// at all — see that reconciler's doc for the full three-tier resolution.
type TelemetrySpec struct {
	// policyRef names a TelemetryPolicy in this ManagedAgent's namespace to apply.
	// +optional
	PolicyRef string `json:"policyRef,omitempty"`
}

// PlacementClaim restricts eligible clusters by one property and its acceptable values.
//
// This form is deprecated in favour of PlacementSpec.clusterSelector. A claim named jurisdiction.agentidp.io or
// region.agentidp.io selects the FleetCluster's jurisdiction or region; any other name selects
// the FleetCluster label of that name. The cluster's own ClusterClaims are no longer read.
type PlacementClaim struct {
	// name is the property name, e.g. region.agentidp.io.
	// +kubebuilder:validation:MinLength=1
	// +required
	Name string `json:"name"`
	// values lists the acceptable values.
	// +kubebuilder:validation:MinItems=1
	// +required
	Values []string `json:"values"`
}

// Label keys a placement's clusterSelector matches besides a FleetCluster's own spec.labels.
// They are derived from the record and cannot be set as labels.
const (
	FleetLabelJurisdiction = "fleet.agentidp.io/jurisdiction"
	FleetLabelRegion       = "fleet.agentidp.io/region"
	FleetLabelOperator     = "fleet.agentidp.io/operator"
	FleetLabelBackend      = "fleet.agentidp.io/backend"
	FleetLabelClusterSet   = "fleet.agentidp.io/cluster-set"
)

// PlacementSpec places the agent onto member clusters of the fleet instead of running it on
// this (hub) cluster. The hub chooses the clusters from its FleetCluster records: Ready ones,
// reserved for the agent's tenant exactly when the tenant is cluster-isolated, in the
// jurisdiction its residency requires, run by a third party only when the tenant allows it,
// and matching the selector. Clusters already running the agent keep it while they stay
// eligible; cordoned or inconsistent clusters take no new agents.
// +kubebuilder:validation:XValidation:rule="!has(self.clusterSelector) || (!has(self.clusterSet) && !has(self.requiredClaims))",message="clusterSelector replaces clusterSet and requiredClaims; use one form"
type PlacementSpec struct {
	// clusterSelector selects FleetClusters by their spec.labels and the derived labels
	// fleet.agentidp.io/jurisdiction, /region, /operator, /backend and /cluster-set. Unset
	// selects every eligible cluster.
	// +optional
	ClusterSelector *metav1.LabelSelector `json:"clusterSelector,omitempty"`

	// clusterSet limits the agent to members of an OCM ManagedClusterSet. This field is
	// deprecated: use clusterSelector with fleet.agentidp.io/cluster-set.
	// +kubebuilder:validation:MinLength=1
	// +optional
	ClusterSet string `json:"clusterSet,omitempty"`

	// numberOfClusters is how many clusters run the agent.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	NumberOfClusters int32 `json:"numberOfClusters,omitempty"`

	// requiredClaims further restrict eligible clusters. This field is deprecated: use
	// clusterSelector. See PlacementClaim for the mapping.
	// +listType=map
	// +listMapKey=name
	// +optional
	RequiredClaims []PlacementClaim `json:"requiredClaims,omitempty"`
}

// ClusterPlacementStatus is one member cluster's copy of a placed agent, as its backend reports
// it.
type ClusterPlacementStatus struct {
	// cluster is the FleetCluster name.
	Cluster string `json:"cluster"`
	// backend is the system that delivers the agent there (ocm, karmada).
	// +optional
	Backend string `json:"backend,omitempty"`
	// operator is who runs the cluster (Platform, ThirdParty), from its FleetCluster. A
	// ThirdParty cluster sees every manifest placed on it and reports its own status.
	// +optional
	Operator string `json:"operator,omitempty"`
	// applied reports whether the cluster's work agent applied the agent's manifests.
	Applied bool `json:"applied"`
	// phase is the spoke agent's status.phase.
	// +optional
	Phase string `json:"phase,omitempty"`
	// ready is the spoke agent's Ready condition status.
	// +optional
	Ready string `json:"ready,omitempty"`
	// endpoint is the spoke agent's status.endpoint.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// conditions are the spoke agent's own conditions, from the cluster's PlacedAgentReport.
	// They are what the cluster says; messages are cut to 1024 characters.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// observedGeneration is the spoke agent's generation the conditions describe.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// operatorVersion is the version of the spoke's operator, as it reports it.
	// +optional
	OperatorVersion string `json:"operatorVersion,omitempty"`
	// lastReportTime is when the cluster last reported; unset when it never has.
	// +optional
	LastReportTime *metav1.Time `json:"lastReportTime,omitempty"`
}

// PlacementStatus is a placed agent's fleet state.
type PlacementStatus struct {
	// jurisdiction is the cluster jurisdiction enforced from tenant and provider residency;
	// empty when unconstrained.
	// +optional
	Jurisdiction string `json:"jurisdiction,omitempty"`
	// clusters lists the clusters the agent is placed on.
	// +listType=map
	// +listMapKey=cluster
	// +optional
	Clusters []ClusterPlacementStatus `json:"clusters,omitempty"`
}

// ManagedAgentSpec defines the desired state of ManagedAgent — the platform's single
// top-level abstraction fanning out to kagent, agent-sandbox, KubeRay/RayService, the
// guardian sidecar, and NetworkPolicy.
// +kubebuilder:validation:XValidation:rule="has(self.placement) == has(oldSelf.placement)",message="placement cannot be added to or removed from an existing agent; recreate it"
// +kubebuilder:validation:XValidation:rule="has(self.sandbox) && has(self.sandbox.className) ? (has(oldSelf.sandbox) && has(oldSelf.sandbox.className) && (self.sandbox.className == oldSelf.sandbox.className || (!has(self.placement) && (has(self.sandbox.enabled) && self.sandbox.enabled) == (has(oldSelf.sandbox.enabled) && oldSelf.sandbox.enabled)))) : !(has(oldSelf.sandbox) && has(oldSelf.sandbox.className))",message="sandbox.className cannot be added or removed, and may change only to a class of the same provider (sandbox.enabled unchanged) on an agent without placement: recreate the agent otherwise"
// +kubebuilder:validation:XValidation:rule="has(self.model) || self.harness.type == 'External'",message="model is required, except for an External harness, which brings its own"
// +kubebuilder:validation:XValidation:rule="self.harness.type != 'External' || !has(self.sandbox) || !has(self.sandbox.enabled) || !self.sandbox.enabled",message="an External harness runs off the platform and cannot be sandboxed"
// +kubebuilder:validation:XValidation:rule="self.harness.type != 'External' || !has(self.tools) || size(self.tools) == 0",message="an External harness calls its own tools; the platform cannot bind tools to it"
// +kubebuilder:validation:XValidation:rule="self.harness.type != 'External' || !has(self.placement)",message="an External harness runs off the platform and cannot be placed on fleet clusters"
type ManagedAgentSpec struct {
	// replicas is the desired harness replica count. Never written by the operator
	// itself — only by users or the scale subresource (HPA/KEDA); hibernation is
	// expressed in child resources, not by rewriting this field. No runtime has replicas to set
	// (admission warns): a sandbox per agent or per session, a kagent 1.0 instance per session,
	// or an External agent running off the platform. It is kept for the scale subresource's
	// contract, which needs a replicas path.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// purpose is a short human-readable statement of what this agent is for — projected onto
	// its AgentCard and served as the A2A card's description (M22).
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Purpose string `json:"purpose,omitempty"`

	// harness declares the agent harness to run.
	// +required
	Harness HarnessSpec `json:"harness"`

	// model selects and configures the model backend. Required, except for an External
	// harness: one that sets it gets a virtual key for the platform's model router, served
	// on the gateway (status.modelAccess), with guardrails.costCeilingUSD as the key's budget.
	// +optional
	Model ModelSpec `json:"model,omitzero"`

	// tools lists the tool bindings available to the agent.
	// +optional
	Tools []ToolSpec `json:"tools,omitempty"`

	// sandbox configures isolated execution for the harness.
	// +optional
	Sandbox SandboxSpec `json:"sandbox,omitempty"`

	// guardrails configures the guardrail policy applied to this agent.
	// +optional
	Guardrails GuardrailSpec `json:"guardrails,omitempty"`

	// telemetry configures the telemetry policy applied to this agent.
	// +optional
	Telemetry TelemetrySpec `json:"telemetry,omitempty"`

	// pipelineBindingRef optionally names a PipelineBinding used to onboard/build the
	// referenced model artifacts on demand.
	// +optional
	PipelineBindingRef string `json:"pipelineBindingRef,omitempty"`

	// placement runs the agent on OCM managed clusters instead of this cluster (M23). The
	// agent is then only a fleet template here: its object graph is propagated to the chosen
	// clusters and their status is fed back into status.placement.
	// +optional
	Placement *PlacementSpec `json:"placement,omitempty"`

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

	// operatorVersion is the version of the operator that last reconciled the agent here. On a
	// member cluster it tells the hub what the cluster runs (Fleet v2 version-skew guard).
	// +optional
	OperatorVersion string `json:"operatorVersion,omitempty"`

	// reportedUsage is this cluster's metered usage of an agent the hub placed here, by hour and
	// meter, over the last 25 hours, for a hub that reads member status (Karmada) to account it.
	// Set only on placed agents, and only where this cluster meters.
	// +kubebuilder:validation:MaxItems=176
	// +listType=atomic
	// +optional
	ReportedUsage []ReportedUsage `json:"reportedUsage,omitempty"`

	// reportedEfficiency is what this cluster's EfficiencyReport says of the agent, without its
	// candidates: a Karmada hub reads it, as Karmada carries nothing else back. Set only on placed
	// agents, and only where this cluster writes the reports.
	// +optional
	ReportedEfficiency *EfficiencyReportStatus `json:"reportedEfficiency,omitempty"`

	// replicas mirrors the harness's current ready replica count (scale subresource): 0 on every
	// runtime, since none scales on spec.replicas.
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// selector is a label selector string over the harness's runtime pods, required by
	// the scale subresource for HPA/KEDA integration. Empty where spec.replicas scales nothing.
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

	// placement reports where a placed agent runs and each cluster's fed-back state (M23).
	// +optional
	Placement *PlacementStatus `json:"placement,omitempty"`

	// modelAccess is where an External agent with spec.model calls the platform's model
	// router, and the Secret holding its key. Unset for every other agent, whose model
	// access the platform wires itself.
	// +optional
	ModelAccess *ModelAccessStatus `json:"modelAccess,omitempty"`

	// conditions represent the current state of the ManagedAgent resource. See the
	// Condition* constants in common_types.go for the full taxonomy this operator emits.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ModelAccessStatus is how an External agent reaches the platform's model router.
type ModelAccessStatus struct {
	// baseURL is the OpenAI-compatible base URL on the gateway: the model router's (…/llm/v1),
	// or, under an intutic-proxy GuardrailPolicy, the agent's own endpoint
	// (…/llm/agents/<namespace>/<name>/v1), its guardian and the Intutic proxy in front of the
	// router.
	BaseURL string `json:"baseURL"`
	// apiKeySecret names the Secret in the agent's namespace whose api-key is the agent's
	// virtual key, sent as Authorization: Bearer <key>. Its budget is
	// spec.guardrails.costCeilingUSD.
	APIKeySecret string `json:"apiKeySecret"`
	// model is the model name the key may call on the router.
	// +optional
	Model string `json:"model,omitempty"`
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
