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

// ModelPoolAdapter names one LoRA adapter registered in a ModelPool's shared registry.
type ModelPoolAdapter struct {
	// name is the adapter's request-time identifier (used as "<baseModel>:<name>").
	// +required
	Name string `json:"name"`
	// artifactRef references a ModelArtifact of format "lora" providing this adapter.
	// +required
	ArtifactRef string `json:"artifactRef"`
}

// ModelPoolAutoscaling bounds the pool's replicas. Under serving.mode RayService it is Ray Serve's
// request-driven autoscaling, rendered into serveConfigV2 (not rayClusterConfig — see
// pkg/ray/serveconfig for why the placement of these bounds matters: rayClusterConfig
// replica-count changes are not propagated by KubeRay, only serveConfigV2-level changes apply in
// place). Under Standalone, maxReplicas above max(minReplicas, 1) gives the serving Deployment a
// HorizontalPodAutoscaler on CPU utilization (targetCPUUtilizationPercentage), which then owns
// its replica count; otherwise the pool runs max(minReplicas, 1) replicas. Where the operator runs
// with the KEDA HTTP add-on, a Standalone pool with minReplicas 0 and scaleToZero scales to zero too.
type ModelPoolAutoscaling struct {
	// minReplicas is the minimum Ray Serve replica count. 0 enables scale-to-zero for
	// worker pods; the RayService head pod never scales to zero regardless of this value. A
	// Standalone pool keeps one replica at 0, unless the operator runs with the KEDA HTTP add-on
	// (docs/guides/modelpool-autoscaling.md).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=0
	// +optional
	MinReplicas int32 `json:"minReplicas,omitempty"`

	// maxReplicas bounds the Ray Serve replica count.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	MaxReplicas int32 `json:"maxReplicas,omitempty"`

	// targetQueueDepth is the target number of ongoing (queued + in-flight) requests per
	// replica the Ray Serve autoscaler scales toward, and a Standalone pool with metric
	// QueueDepth too.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=4
	// +optional
	TargetQueueDepth int32 `json:"targetQueueDepth,omitempty"`

	// targetCPUUtilizationPercentage is the average CPU utilization (of each replica's CPU
	// request) a Standalone pool's HorizontalPodAutoscaler scales toward. Unset means 80. Needs
	// the cluster's resource metrics API (metrics-server).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	TargetCPUUtilizationPercentage *int32 `json:"targetCPUUtilizationPercentage,omitempty"`

	// metric is what a Standalone pool scales on. CPU (the default) is a HorizontalPodAutoscaler
	// on each replica's CPU utilization. QueueDepth is a KEDA ScaledObject on the engine's own
	// queue: the requests waiting and running per replica (vLLM's vllm:num_requests_waiting and
	// vllm:num_requests_running, SGLang's sglang:num_queue_reqs and sglang:num_running_reqs, as
	// Prometheus scrapes them), toward targetQueueDepth. QueueDepth needs KEDA and Prometheus
	// (docs/guides/modelpool-autoscaling.md) and engine vllm or sglang.
	// +kubebuilder:validation:Enum=CPU;QueueDepth
	// +kubebuilder:default=CPU
	// +optional
	Metric string `json:"metric,omitempty"`
}

// ModelPoolAutoscaling.metric values.
const (
	AutoscalingMetricCPU        = "CPU"
	AutoscalingMetricQueueDepth = "QueueDepth"
)

// ScalesOnQueueDepth reports whether a Standalone pool's autoscaler is a KEDA ScaledObject on its
// engine's queue.
func (a ModelPoolAutoscaling) ScalesOnQueueDepth() bool {
	return a.Metric == AutoscalingMetricQueueDepth
}

// StandaloneReplicas is the replica count a Standalone pool runs without an autoscaler, and the
// floor it scales from with one: never zero, except behind the KEDA HTTP add-on, which sets its own.
func (a ModelPoolAutoscaling) StandaloneReplicas() int32 { return max(a.MinReplicas, 1) }

// StandaloneHPA reports whether a Standalone pool scales with a HorizontalPodAutoscaler: its
// maxReplicas lies above its floor.
func (a ModelPoolAutoscaling) StandaloneHPA() bool { return a.MaxReplicas > a.StandaloneReplicas() }

// ModelPoolServing.engine values.
const (
	// ServingEngineVLLM runs vLLM's OpenAI-compatible server (the default; the only engine
	// the RayService mode can run, since Ray Serve LLM is vLLM by construction).
	ServingEngineVLLM = "vllm"
	// ServingEngineSGLang runs SGLang's OpenAI-compatible server — RadixAttention prefix
	// caching and structured-output performance for workloads where vLLM falls short.
	// Standalone mode only.
	ServingEngineSGLang = "sglang"
	// ServingEngineOllama runs Ollama's server (OpenAI-compatible at /v1): a GGUF model pulled
	// from the Ollama library or a Hugging Face GGUF repo, served on CPU or GPU with no
	// compilation step — the real-token path a laptop-sized kind cluster can run in seconds.
	// Standalone mode only.
	ServingEngineOllama = "ollama"
)

// ModelPoolServing selects the serving implementation backing this pool.
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || self.engine == 'vllm' || (has(self.mode) && self.mode == 'Standalone')",message="serving.engine is only selectable with mode=Standalone; RayService is Ray Serve LLM, which is vLLM by construction"
type ModelPoolServing struct {
	// mode selects between the production RayService/Ray-Serve-LLM path and a Standalone
	// Deployment+Service running the engine's own OpenAI-compatible server — CPU-testable on
	// kind with vLLM, GPU-capable with either engine when spec.hardware names an accelerator.
	// +kubebuilder:validation:Enum=RayService;Standalone
	// +kubebuilder:default=RayService
	// +optional
	Mode string `json:"mode,omitempty"`

	// engine selects the inference server for mode=Standalone: vllm (default), sglang or
	// ollama. Refused with mode=RayService. Switching the engine on a live pool replaces the
	// Deployment's container in place; a pool never runs two engines at once.
	// +kubebuilder:validation:Enum=vllm;sglang;ollama
	// +kubebuilder:default=vllm
	// +optional
	Engine string `json:"engine,omitempty"`

	// disaggregation splits the pool into prefill and decode replicas (llm-d's P/D): prefill
	// replicas compute a prompt's KV cache and hand it to a decode replica over NIXL, which
	// generates the reply; the endpoint picker sends each request to a pair. It pays off for
	// prompt-heavy load on GPUs with RDMA or NVLink between them. Needs engine vllm,
	// routing.mode InferencePool and an accelerated spec.hardware. Not yet run on GPUs: see
	// docs/guides/inference-pool-routing.md.
	// +optional
	Disaggregation *ModelPoolDisaggregation `json:"disaggregation,omitempty"`

	// className names the ServingClass that serves this pool beyond its engine (AIBrix's LoRA
	// adapters and autoscaling, say). Unset, the pool is served as without a class. Needs mode
	// Standalone and engine vllm; fixed for the pool's lifetime.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ClassName string `json:"className,omitempty"`
}

// ModelPoolDisaggregation sizes a prefill/decode pool. Each replica gets spec.hardware.
type ModelPoolDisaggregation struct {
	// prefillReplicas is how many replicas compute prompts.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	PrefillReplicas int32 `json:"prefillReplicas,omitempty"`
	// decodeReplicas is how many replicas generate replies.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	DecodeReplicas int32 `json:"decodeReplicas,omitempty"`
}

// ModelPoolRouting.mode values.
const (
	// RoutingModeService routes the pool's traffic to its own Service, which balances
	// connections round-robin across replicas. The default.
	RoutingModeService = "Service"
	// RoutingModeInferencePool routes it through the shared Gateway to a Gateway API Inference
	// Extension InferencePool, whose endpoint picker (llm-d's) chooses a replica per request by
	// queue depth, KV-cache use and prefix-cache hits.
	RoutingModeInferencePool = "InferencePool"
)

// ModelPoolRouting selects how the model router reaches the pool's replicas.
// +kubebuilder:validation:XValidation:rule="!has(self.canaryOf) || (has(self.mode) && self.mode == 'InferencePool')",message="routing.canaryOf needs routing.mode InferencePool: the primary's route splits traffic between two InferencePools"
// +kubebuilder:validation:XValidation:rule="!has(self.objectives) || (has(self.mode) && self.mode == 'InferencePool')",message="routing.objectives needs routing.mode InferencePool: the endpoint picker enforces them"
type ModelPoolRouting struct {
	// mode is Service (the default: the pool's Service balances round-robin) or InferencePool
	// (an endpoint picker on the shared Gateway chooses the replica per request). InferencePool
	// needs serving.mode Standalone and engine vllm or sglang, whose metrics the picker reads.
	// +kubebuilder:validation:Enum=Service;InferencePool
	// +kubebuilder:default=Service
	// +optional
	Mode string `json:"mode,omitempty"`

	// endpointPicker sizes the pool's endpoint picker (InferencePool mode).
	// +optional
	EndpointPicker *ModelPoolEndpointPicker `json:"endpointPicker,omitempty"`

	// canaryOf makes this pool a weighted canary of another pool in the namespace: the primary's
	// route sends weightPercent of its requests here. This pool then also answers to the
	// primary's model name (vLLM only: a canary serves both names). One canary per primary.
	// +optional
	CanaryOf *ModelPoolCanary `json:"canaryOf,omitempty"`

	// objectives are the request priorities the pool's endpoint picker enforces (llm-d
	// InferenceObjectives). An agent opts in with spec.model.objective; its requests then carry
	// the objective's name, and when the pool is saturated the picker serves higher priorities
	// first and refuses requests of negative priority (sheddable). A request naming no objective
	// has priority 0.
	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=name
	// +optional
	Objectives []ModelPoolObjective `json:"objectives,omitempty"`
}

// ModelPoolObjective is one request priority of a pool.
type ModelPoolObjective struct {
	// name identifies the objective; agents name it in spec.model.objective.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=40
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +required
	Name string `json:"name"`

	// priority orders requests when the pool is saturated: higher first. Negative is sheddable,
	// refused while the pool is saturated.
	// +required
	Priority int32 `json:"priority"`
}

// Objective returns the pool's objective named name, if it declares one.
func (r ModelPoolRouting) Objective(name string) (ModelPoolObjective, bool) {
	for _, o := range r.Objectives {
		if o.Name == name {
			return o, true
		}
	}
	return ModelPoolObjective{}, false
}

// ModelPoolEndpointPicker sizes a pool's endpoint picker.
type ModelPoolEndpointPicker struct {
	// failureMode is what the Gateway does while the picker does not answer: FailOpen (the
	// default) routes to any ready replica, FailClose refuses the request.
	// +kubebuilder:validation:Enum=FailOpen;FailClose
	// +kubebuilder:default=FailOpen
	// +optional
	FailureMode string `json:"failureMode,omitempty"`

	// resources are the picker container's requests and limits. Unset: 100m CPU and 128Mi
	// requested, 512Mi limit.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

// ModelPoolCanary names the pool this one is a canary of, and its share of that pool's traffic.
type ModelPoolCanary struct {
	// modelPoolRef names the primary pool, in this namespace.
	// +kubebuilder:validation:MinLength=1
	// +required
	ModelPoolRef string `json:"modelPoolRef"`

	// weightPercent is the share of the primary's requests this pool serves.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=99
	// +required
	WeightPercent int32 `json:"weightPercent"`
}

// ModelPoolCache is the pool's persistent local storage for model files.
type ModelPoolCache struct {
	// size is the volume's requested capacity (e.g. "20Gi").
	// +required
	Size resource.Quantity `json:"size"`
	// storageClassName selects the StorageClass; unset uses the cluster default.
	// +optional
	StorageClassName *string `json:"storageClassName,omitempty"`
	// accessMode is the volume's access mode. ReadWriteOnce binds the cache to one pod, so a
	// pool with more than one replica needs ReadWriteMany (admission refuses the mismatch).
	// +kubebuilder:validation:Enum=ReadWriteOnce;ReadWriteMany
	// +kubebuilder:default=ReadWriteOnce
	// +optional
	AccessMode string `json:"accessMode,omitempty"`
}

// ModelPoolStorage configures a pool's local storage.
type ModelPoolStorage struct {
	// cache, when set, backs the pool's model directory with a PersistentVolumeClaim
	// (<pool>-cache, owned by the pool): the synced model files and the engine's own download
	// cache survive pod restarts instead of being fetched again. Unset means an emptyDir.
	// +optional
	Cache *ModelPoolCache `json:"cache,omitempty"`
}

// ModelPoolSpec defines the desired state of ModelPool — a shared base model + LoRA
// registry backing many ManagedAgents, mapping to one RayService.
// +kubebuilder:validation:XValidation:rule="!has(self.routing) || !has(self.routing.mode) || self.routing.mode != 'InferencePool' || (has(self.serving) && has(self.serving.mode) && self.serving.mode == 'Standalone' && (!has(self.serving.engine) || self.serving.engine in ['vllm', 'sglang']))",message="routing.mode InferencePool needs serving.mode Standalone with engine vllm or sglang: Ray Serve routes its own replicas, and Ollama exports no load metrics for the endpoint picker"
// +kubebuilder:validation:XValidation:rule="!has(self.routing) || !has(self.routing.canaryOf) || !has(self.serving) || !has(self.serving.engine) || self.serving.engine == 'vllm'",message="routing.canaryOf needs engine vllm: a canary also answers to its primary's model name, which only vLLM's --served-model-name can do"
// +kubebuilder:validation:XValidation:rule="!has(self.serving) || !has(self.serving.disaggregation) || ((!has(self.serving.engine) || self.serving.engine == 'vllm') && has(self.serving.mode) && self.serving.mode == 'Standalone' && has(self.routing) && has(self.routing.mode) && self.routing.mode == 'InferencePool' && has(self.hardware) && has(self.hardware.accelerator) && self.hardware.accelerator.startsWith('gpu-'))",message="serving.disaggregation needs serving.mode Standalone, engine vllm, routing.mode InferencePool and a GPU spec.hardware: prefill and decode replicas hand KV caches over NIXL, and the endpoint picker pairs them"
// +kubebuilder:validation:XValidation:rule="!has(self.serving) || !has(self.serving.disaggregation) || !has(self.autoscaling) || !has(self.autoscaling.maxReplicas) || self.autoscaling.maxReplicas <= 1",message="serving.disaggregation sizes its replicas itself (prefillReplicas, decodeReplicas); leave autoscaling.maxReplicas unset"
// +kubebuilder:validation:XValidation:rule="!has(self.autoscaling) || !has(self.autoscaling.metric) || self.autoscaling.metric != 'QueueDepth' || (has(self.serving) && has(self.serving.mode) && self.serving.mode == 'Standalone' && (!has(self.serving.engine) || self.serving.engine in ['vllm', 'sglang']))",message="autoscaling.metric QueueDepth needs serving.mode Standalone with engine vllm or sglang: Ray Serve scales on its own queue already, and Ollama exports no queue metric"
// +kubebuilder:validation:XValidation:rule="has(self.serving) && has(self.serving.className) ? (has(oldSelf.serving) && has(oldSelf.serving.className) && self.serving.className == oldSelf.serving.className) : !(has(oldSelf.serving) && has(oldSelf.serving.className))",message="serving.className cannot be added, removed or changed: recreate the pool"
// +kubebuilder:validation:XValidation:rule="!has(self.serving) || !has(self.serving.className) || (has(self.serving.mode) && self.serving.mode == 'Standalone' && (!has(self.serving.engine) || self.serving.engine == 'vllm'))",message="serving.className needs serving.mode Standalone with engine vllm: an aibrix class manages the pool's vLLM Deployment, and a nim class runs a NIM, its own engine"
type ModelPoolSpec struct {
	// baseModel is the public model identifier agents/router use to address this pool.
	// +required
	BaseModel string `json:"baseModel"`

	// artifactRef references the provenance-verified, license-gated ModelArtifact to
	// serve. The pool is not created until this artifact is Verified and LicenseApproved.
	// +required
	ArtifactRef string `json:"artifactRef"`

	// hardware configures the accelerator profile backing this pool.
	// +optional
	Hardware *HardwareSpec `json:"hardware,omitempty"`

	// quantization selects a quantization/precision profile.
	// +kubebuilder:validation:Enum=none;gguf;awq;gptq;fp8;int8;int4;unsloth-dynamic
	// +kubebuilder:default=none
	// +optional
	Quantization string `json:"quantization,omitempty"`

	// adapters lists the LoRA adapters multiplexed onto this pool's base model.
	// +optional
	Adapters []ModelPoolAdapter `json:"adapters,omitempty"`

	// autoscaling configures Ray Serve request-driven autoscaling.
	// +optional
	Autoscaling ModelPoolAutoscaling `json:"autoscaling,omitempty"`

	// scaleToZero allows worker replicas to scale to zero when idle. A pointer so an explicit
	// false survives typed-client round trips — see GuardrailDLPSpec.Secrets. nil means true.
	// +kubebuilder:default=true
	// +optional
	ScaleToZero *bool `json:"scaleToZero,omitempty"`

	// serving selects the serving implementation (RayService in production; Standalone
	// for CPU-testable local/kind development).
	// +optional
	Serving ModelPoolServing `json:"serving,omitempty"`

	// storage configures the pool's local storage (a persistent model cache).
	// +optional
	Storage *ModelPoolStorage `json:"storage,omitempty"`

	// routing selects how the model router reaches the pool's replicas: through the pool's
	// Service (the default) or through an InferencePool on the shared Gateway.
	// +optional
	Routing ModelPoolRouting `json:"routing,omitempty"`
}

// ModelPoolStatus defines the observed state of ModelPool.
type ModelPoolStatus struct {
	// liteLLMModelName is the model name this pool is registered under in the platform's
	// model router (LiteLLM) once it is Serving — what a ManagedAgent pinned to this pool
	// requests, and what its virtual key is scoped to. Empty until registered, or when the
	// operator runs without a router (agents then reach servingEndpoint directly).
	// +optional
	LiteLLMModelName string `json:"liteLLMModelName,omitempty"`

	// servingEndpoint is the in-cluster OpenAI-compatible endpoint for this pool.
	// +optional
	ServingEndpoint string `json:"servingEndpoint,omitempty"`

	// loadedAdapters lists the adapter names currently loaded and routable.
	// +optional
	LoadedAdapters []string `json:"loadedAdapters,omitempty"`

	// replicas mirrors the current Ray Serve replica count.
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// objectives are the routing.objectives registered in the model router, each under its own
	// model name (litellm.PoolObjectiveModelName).
	// +optional
	Objectives []string `json:"objectives,omitempty"`

	// inferencePool names the pool's InferencePool (routing.mode InferencePool).
	// +optional
	InferencePool string `json:"inferencePool,omitempty"`

	// headReady reports whether the RayService head pod is up — surfaced separately
	// because, unlike workers, the head never scales to zero and represents this pool's
	// floor cost.
	// +optional
	HeadReady bool `json:"headReady,omitempty"`

	// conditions represent the current state of the ModelPool resource, including
	// ArtifactReady (gates RayService creation) and Serving (endpoint is reachable).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Endpoint",type=string,JSONPath=`.status.servingEndpoint`
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=`.status.replicas`

// ModelPool is the Schema for the modelpools API
type ModelPool struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ModelPool
	// +required
	Spec ModelPoolSpec `json:"spec"`

	// status defines the observed state of ModelPool
	// +optional
	Status ModelPoolStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ModelPoolList contains a list of ModelPool
type ModelPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ModelPool `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ModelPool{}, &ModelPoolList{})
		return nil
	})
}
