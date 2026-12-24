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

// Package v1beta1 contains the shared types, constants, and conventions used by every
// Agent-IDP CRD. It is intentionally the first file in this package: every other *_types.go
// file depends on it.
package v1beta1

// Condition types used across Agent-IDP CRDs (per the conditions taxonomy: the aggregate
// Ready condition plus one per sub-reconciler, plus pipeline-specific conditions).
const (
	ConditionReady        = "Ready"
	ConditionModelReady   = "ModelReady"
	ConditionHarnessReady = "HarnessReady"
	ConditionSandboxReady = "SandboxReady"
	// ConditionSandboxMemory reports, for sandbox.hibernation=Snapshot, whether the last
	// suspension kept the process's memory and whether the last resume restored it. It is
	// informational: it never gates Ready.
	ConditionSandboxMemory  = "SandboxMemory"
	ConditionGuardrailReady = "GuardrailReady"
	ConditionNetworkReady   = "NetworkReady"
	// ConditionGatewayReady reports the M15 agentgateway traffic-plane sub-reconciler's
	// outcome — whether this agent's per-agent HTTPRoute/AgentgatewayBackend were
	// provisioned and accepted by the gateway control plane.
	ConditionGatewayReady     = "GatewayReady"
	ConditionPolicyBlocked    = "PolicyBlocked"
	ConditionDegraded         = "Degraded"
	ConditionVerified         = "Verified"
	ConditionLicenseApproved  = "LicenseApproved"
	ConditionTrainingComplete = "TrainingComplete"
	ConditionServing          = "Serving"
	ConditionArtifactReady    = "ArtifactReady"
	// ConditionRouterRegistered reports whether a Serving ModelPool is registered in the
	// platform's model router (LiteLLM) under status.liteLLMModelName.
	ConditionRouterRegistered = "RouterRegistered"
	// ConditionTelemetryReady reports the telemetry sub-reconciler's outcome. It is
	// deliberately excluded from the aggregate Ready computation (LLD §2's pseudocode
	// calls telemetry.Ensure without tracking it into the allReady/anyFailed checks) —
	// a metering hiccup should not block an otherwise-healthy agent from serving.
	ConditionTelemetryReady = "TelemetryReady"
	// ConditionBillingReady, on a TelemetryPolicy with spec.billing, is True when every agent
	// the policy applies to resolves a billing subject and the credential Secret exists;
	// False names what is missing (the operator renders the rest regardless).
	ConditionBillingReady = "BillingReady"
	// ConditionPlaced (M23) reports fleet placement for a ManagedAgent with spec.placement:
	// clusters were selected and every one applied the agent's manifests.
	ConditionPlaced = "Placed"
)

// Phase is the coarse-grained lifecycle phase surfaced on ManagedAgent.status.phase.
type Phase string

const (
	PhasePending      Phase = "Pending"
	PhaseProvisioning Phase = "Provisioning"
	PhaseReady        Phase = "Ready"
	PhaseIdle         Phase = "Idle"
	PhaseHibernated   Phase = "Hibernated"
	PhaseTerminating  Phase = "Terminating"
	PhaseFailed       Phase = "Failed"
)

// ManagedAgent.spec.harness.type values (matching HarnessSpec's Enum marker). Named
// constants for the values referenced from Go code (adapters, tests) — the CRD-level enum
// in managedagent_types.go remains the source of truth for the full catalog.
const (
	HarnessTypeDeclarative = "Declarative"
	HarnessTypeCustom      = "Custom"
	HarnessTypeExternal    = "External"
)

// ManagedAgent.spec.model.backend values (matching ModelSpec's Enum marker).
const (
	ModelBackendExternalAPI = "ExternalAPI"
	ModelBackendVLLM        = "VLLM"
	ModelBackendSGLang      = "SGLang"
	ModelBackendOllama      = "Ollama"
	// ModelBackendVendor is a model a vendor hosts behind its own CLI's protocol (spec.model.vendor):
	// the harness calls the vendor itself, through the agent's egress gateway, which holds the
	// credential and inspects what it can.
	ModelBackendVendor = "Vendor"
)

// Finalizer is attached to every Agent-IDP CRD instance that owns externally-reconciled
// resources (kagent objects, RayServices, Sandboxes, Workflows, ...), guaranteeing ordered
// teardown before the owning object is removed from etcd.
const Finalizer = "platform.agentidp.io/cleanup"

// Well-known labels stamped by the operator on every resource it manages, including
// third-party children (kagent Agent/ModelConfig, RayService, Sandbox, ...). Consumed by
// NetworkPolicy generation, the guardian injection webhook, and the metering pipeline.
const (
	// LabelManaged marks a resource as owned/managed by the Agent-IDP operator.
	LabelManaged = "platform.agentidp.io/managed"
	// LabelAgent carries the owning ManagedAgent's name.
	LabelAgent = "platform.agentidp.io/agent"
	// LabelModelPool marks the serving pods of a ModelPool with the pool's name — every engine's
	// builder stamps it, and it is what the model router's egress policy and the pool's own
	// NetworkPolicy select (pkg/netpolicy.BuildModelPoolNetworkPolicy).
	LabelModelPool = "platform.agentidp.io/model-pool"
	// LabelSession names the AgentSession an object belongs to (a per-session SandboxClaim).
	LabelSession = "platform.agentidp.io/session"
	// LabelTenant carries the owning Tenant's identifier.
	LabelTenant = "platform.agentidp.io/tenant"
	// LabelInjectGuardian marks a ManagedAgent, and the pods the guardian renderers build
	// for it, as guardian-bearing. A label (not an annotation) because NetworkPolicies
	// select on it: the approvals API, memory-mcp and usage-ingest admit these pods from
	// any namespace by this label.
	LabelInjectGuardian = "platform.agentidp.io/inject-guardian"
	// LabelGuardian marks the pods that ARE a guardian: the per-agent guardian proxy
	// Deployment a kagent-routed agent's model traffic goes through. Network policies select
	// them by it (the agent's workers may reach these pods and nothing else in the namespace).
	LabelGuardian = "platform.agentidp.io/guardian"
	// LabelOwnerKind, LabelOwnerNamespace, and LabelOwnerName identify the ModelArtifact/
	// ModelBuild (or other future pipeline-triggering object) that requested an Argo
	// Workflow run. Stamped instead of a Kubernetes ownerReference because the run and its
	// owner live in different namespaces (Workflows run in agentidp-pipelines; the owner
	// can be in any tenant namespace) and ownerReferences don't support cross-namespace
	// ownership/GC — see pkg/pipelinerunner.OwnerRef's doc.
	LabelOwnerKind      = "platform.agentidp.io/owner-kind"
	LabelOwnerNamespace = "platform.agentidp.io/owner-namespace"
	LabelOwnerName      = "platform.agentidp.io/owner-name"
	// LabelOwnerUID additionally pins a Workflow to the EXACT owner object that requested
	// it, not just its (kind, namespace, name) triple. Kind/namespace/name alone collide
	// across a delete-then-recreate of the same-named owner (a real, live-found M19 bug:
	// AgentWorkflowReconciler.reconcileDelete never hard-deletes the Workflow it
	// submitted, only patches spec.shutdown=Terminate — matching ModelArtifact/
	// ModelBuild's own "Argo's own TTL/retention still GCs it" precedent — so a
	// same-named AgentWorkflow recreated before that GC runs would otherwise reattach to
	// its predecessor's already-cancelled run via FindByOwner's label match alone). A
	// fresh UID on every Create means a recreated owner's own lookup never matches a
	// predecessor's stale run, even while both carry the identical kind/namespace/name.
	LabelOwnerUID = "platform.agentidp.io/owner-uid"
)

// Well-known annotations.
const (
	// AnnotationLastActivity is the RFC 3339 time the gateway last saw traffic for the object,
	// stamped by the ext-proc pod and throttled to about once a minute. On an AgentSession it
	// is the session router's last routed turn; together with status.usage.lastEventTime it
	// anchors the session sandbox's idle TTL (spec.sandbox.ttlSeconds) and the agent's activity
	// signal. On a ManagedAgent whose sandbox suspends on idle (spec.sandbox.hibernation=
	// Suspend) it is the last request for the agent: it anchors the idle deadline and, once
	// newer than the suspension, resumes the Sandbox.
	AnnotationLastActivity = "platform.agentidp.io/last-activity"
	// AnnotationActiveTasks, on an AgentSession, lists the tasks the session router saw start
	// and not yet end (a JSON array of the harness's task ids). While it lists any, the session
	// is active: a turn sent without waiting runs on with no one watching, and its sandbox must
	// not be reaped as idle. The router checks each task about once a minute and drops the ones
	// that ended.
	AnnotationActiveTasks = "platform.agentidp.io/active-tasks"
	// AnnotationPushTasks, on an AgentSession or a ManagedAgent, lists the tasks the gateway
	// delivers push notifications for (a JSON array of the harness's task ids); their callbacks,
	// which carry the receivers' credentials, are in the Secret agentidp-push-<session>, or
	// agentidp-push-agent-<agent>, that the object owns.
	AnnotationPushTasks = "platform.agentidp.io/push-tasks"
	// AnnotationSandboxTemplateHash, on an agent-scoped SandboxClaim, is the hash of the
	// per-agent SandboxTemplate's spec the claim's Sandbox was created from. agent-sandbox
	// never rolls a claimed Sandbox onto a changed template, so the sandbox facet recreates
	// the claim when the hash moves (a new image, a newly bound tool, a model change).
	AnnotationSandboxTemplateHash = "platform.agentidp.io/sandbox-template-hash"
	// AnnotationEfficiency set to "ignore" keeps an object out of the efficiency reports.
	AnnotationEfficiency = "platform.agentidp.io/efficiency"
	// EfficiencyApply is AnnotationEfficiency's value that lets the operator, where it runs with
	// EFFICIENCY_APPLY, apply the findings that only stop what is idle.
	EfficiencyApply = "apply"
	// AnnotationEfficiencyApplied records what was applied, by finding type: when, and the merge patch
	// that undoes it. A finding on record is not applied again; delete its record to allow that.
	AnnotationEfficiencyApplied = "platform.agentidp.io/efficiency-applied"
	// AnnotationCompareModel on a ModelPool names a model of the model router whose price for the
	// pool's own tokens the efficiency report compares the pool with. Name one that answers as well.
	AnnotationCompareModel = "platform.agentidp.io/compare-model"
)

// FieldManager is the server-side-apply field manager identity used for every apply the
// operator issues, including against third-party CRDs (kagent, RayService, Sandbox, Workflow).
const FieldManager = "agent-idp-operator"

// PRCProviders lists the provider identifiers whose *hosted API* endpoints are subject to
// the PRC Cybersecurity Law / Data Security Law / PIPL / National Intelligence Law
// jurisdiction. Self-hosting the underlying open weights via ModelArtifact/ModelPool is a
// distinct, lower-risk path and is not covered by this list (see the ProviderPolicy CEL
// rule in providerpolicy_types.go).
//
// This slice must stay in sync with the literal provider list embedded in that CEL rule —
// a unit test in providerpolicy_types_test.go asserts the two never drift apart — and with
// the jurisdiction table used by pkg/providerrouter for runtime enforcement.
var PRCProviders = []string{
	"deepseek", "qwen", "glm", "kimi", "minimax",
	"doubao", "ernie", "hunyuan", "stepfun", "yi", "spark",
}

// AllowedProviders enumerates every provider identifier a ProviderPolicy or ModelRoute may
// reference: frontier APIs, aggregators, self-hosted, and the PRC-gated set above.
var AllowedProviders = []string{
	"openai", "anthropic", "google", "bedrock", "azure-openai", "mistral", "cohere", "xai",
	"openrouter", "together", "fireworks", "groq", "deepinfra", "novita", "hyperbolic",
	"self-hosted",
	"deepseek", "qwen", "glm", "kimi", "minimax", "doubao", "ernie", "hunyuan", "stepfun", "yi", "spark",
}

// HardwareSpec describes the accelerator profile requested for a self-hosted model
// backend, read from ModelPool.spec.hardware. TPUs are refused rather than ignored: no serving
// engine here runs on them.
// +kubebuilder:validation:XValidation:rule="!has(self.accelerator) || !self.accelerator.startsWith('tpu-')",message="no serving engine here runs on TPUs: use a gpu-* accelerator, or none"
// +kubebuilder:validation:XValidation:rule="!has(self.fractional) || self.fractional == 'none' || (has(self.accelerator) && self.accelerator.startsWith('gpu-') && (!has(self.count) || self.count == 1))",message="fractional GPU sharing needs a gpu-* accelerator and count 1: a workload gets one share of one GPU"
// +kubebuilder:validation:XValidation:rule="!(has(self.fractional) && self.fractional == 'kai') || has(self.gpuFraction)",message="fractional kai needs gpuFraction, the share of a GPU KAI Scheduler gives"
// +kubebuilder:validation:XValidation:rule="!has(self.gpuFraction) || (has(self.fractional) && self.fractional in ['kai', 'timeslice', 'mps'])",message="gpuFraction needs fractional kai, timeslice or mps"
type HardwareSpec struct {
	// accelerator selects the compute class backing this workload: a gpu-* value requests count
	// NVIDIA GPUs of that model, matched to nodes by the GKE accelerator label or the GPU
	// Operator's product label (or, with DRA allocation, by the device's product name).
	// +kubebuilder:validation:Enum=none;gpu-l4;gpu-a100;gpu-h100;gpu-b200;tpu-v5e;tpu-v6e
	// +kubebuilder:default=none
	// +optional
	Accelerator string `json:"accelerator,omitempty"`

	// fractional runs the workload on one share of a GPU that nodes already share: timeslice
	// (time-slicing, no memory isolation), mps (NVIDIA MPS, the pod gets hostIPC) or mig (a MIG
	// slice, single strategy). The node's sharing is set up by the cluster (a GKE node pool's
	// gpu-sharing-strategy or partition size, or the GPU Operator's config); this selects it.
	// kai is KAI Scheduler's own sharing of whole GPUs, gpuFraction of one each, with no node
	// setup: Standalone pools whose pods KAI schedules (the operator's kai.enabled).
	// +kubebuilder:validation:Enum=none;mig;mps;timeslice;kai
	// +kubebuilder:default=none
	// +optional
	Fractional string `json:"fractional,omitempty"`

	// gpuFraction is the share of one GPU each pod uses, from 0.001 to 0.999 ("0.5": half the
	// GPU's memory). With kai (required) KAI Scheduler reserves it and places pods by it; it caps
	// each pod's GPU memory at its share only in its HamiCore sharing mode. With timeslice or mps
	// (optional) nothing caps a pod's memory, and an engine claims the whole GPU unless given its
	// share: set it when several engines share a GPU (vLLM and SGLang keep to it; a NIM cannot).
	// +kubebuilder:validation:Pattern=`^0\.[0-9]{0,2}[1-9]$`
	// +optional
	GPUFraction string `json:"gpuFraction,omitempty"`

	// count is the number of accelerator units requested.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	// +optional
	Count int32 `json:"count,omitempty"`
}

// QuantizationEnumMarker documents the enum shared by ManagedAgent.spec.model.quantization,
// ModelPool.spec.quantization, and ModelArtifact.spec.quantization; kept here as the single
// place to update when the shared value set changes.  Applied via marker copy-paste on each
// field (controller-gen does not support a referenceable enum type in the go/v4 layout).
const QuantizationEnumMarkerValues = "none;gguf;awq;gptq;fp8;int8;int4;unsloth-dynamic"

// ChildResourceStatus records one operator-owned child object, surfaced on the parent's
// status for `kubectl get -o wide`-style visibility and the debugging playbook.
type ChildResourceStatus struct {
	// kind is the child object's Kind (e.g. "RayService", "Sandbox", "Agent").
	// +required
	Kind string `json:"kind"`
	// name is the child object's name.
	// +required
	Name string `json:"name"`
	// ready mirrors the child's own readiness signal, if any.
	// +optional
	Ready bool `json:"ready,omitempty"`
}

// SourceRef points at a model's origin for the onboarding pipeline (ModelArtifact.spec.source).
type SourceRef struct {
	// type identifies the source system. The onboarding pipeline (images/model-onboard)
	// handles huggingface (downloaded into the platform's model store), s3 (verified where it
	// already is — a fine-tune export), ollama (a model of the Ollama library, verified
	// against the registry's manifest and pulled by the engine itself) and oci (an image that
	// serves the model, such as an NVIDIA NIM, verified against its registry's manifest; format
	// image); gcs and pvc are reserved and fail onboarding with a plain message.
	// +kubebuilder:validation:Enum=huggingface;oci;s3;gcs;pvc;ollama
	// +required
	Type string `json:"type"`
	// ref is the source-specific reference: a Hugging Face repo id (for a GGUF repo,
	// "<repo>:<quant>" picks one file), an s3:// URI, an Ollama library name ("qwen2.5:0.5b"),
	// an image reference ("nvcr.io/nim/meta/llama-3.2-1b-instruct:1.12.0").
	// +required
	Ref string `json:"ref"`
}

// LicenseGate expresses an allow/deny policy evaluated during model onboarding
// (ModelArtifact.spec.provenance.licenseGate).
type LicenseGate struct {
	// allow lists the license identifiers permitted for this artifact.
	// +optional
	Allow []string `json:"allow,omitempty"`
	// onViolation is the action taken when the detected license is not in allow.
	// +kubebuilder:validation:Enum=block;warn
	// +kubebuilder:default=block
	// +optional
	OnViolation string `json:"onViolation,omitempty"`
}
