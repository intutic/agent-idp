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

// ModelPoolAdapter names one LoRA adapter registered in a ModelPool's shared registry.
type ModelPoolAdapter struct {
	// name is the adapter's request-time identifier (used as "<baseModel>:<name>").
	// +required
	Name string `json:"name"`
	// artifactRef references a ModelArtifact of format "lora" providing this adapter.
	// +required
	ArtifactRef string `json:"artifactRef"`
}

// ModelPoolAutoscaling configures Ray Serve's request-driven autoscaling, rendered into
// serveConfigV2 (not rayClusterConfig — see pkg/ray/serveconfig for why the placement of
// these bounds matters: rayClusterConfig replica-count changes are not propagated by
// KubeRay, only serveConfigV2-level changes apply in place).
type ModelPoolAutoscaling struct {
	// minReplicas is the minimum Ray Serve replica count. 0 enables scale-to-zero for
	// worker pods; the RayService head pod never scales to zero regardless of this value.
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
	// replica the Ray Serve autoscaler scales toward.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=4
	// +optional
	TargetQueueDepth int32 `json:"targetQueueDepth,omitempty"`
}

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
