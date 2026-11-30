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

// Serving providers a ServingClass names (ServingClassSpec.Provider).
const (
	// ServingProviderAIBrix serves a Standalone vLLM pool with AIBrix's controllers: LoRA adapters
	// as ModelAdapters and autoscaling as a PodAutoscaler.
	ServingProviderAIBrix = "aibrix"
	// ServingProviderNIM serves a pool with NVIDIA's NIM Operator: the pool's artifact is a NIM
	// image (format image), run as a NIMService on the pool's GPUs.
	ServingProviderNIM = "nim"
)

// ServingClassNIM configures a nim class. Its Secrets are in each pool's namespace, which their
// owner creates (docs/guides/serving-classes.md): the operator never handles an NGC key.
type ServingClassNIM struct {
	// authSecretName names the Secret whose NGC_API_KEY the NIM downloads its model with.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	AuthSecretName string `json:"authSecretName"`

	// imagePullSecretName names the docker-registry Secret that pulls the NIM image from nvcr.io.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	ImagePullSecretName string `json:"imagePullSecretName"`

	// cacheSize is the volume each pool's NIM caches its model on.
	// +kubebuilder:default="50Gi"
	// +optional
	CacheSize *resource.Quantity `json:"cacheSize,omitempty"`

	// storageClassName is that volume's StorageClass; empty uses the cluster's default.
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`

	// env is set on every NIM of the class: NIM's own settings, such as NIM_MAX_MODEL_LEN (a
	// model's full context may need more KV cache than its GPU holds) or NIM_MODEL_PROFILE.
	// NGC_API_KEY comes from authSecretName.
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=name
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`
}

// Autoscalers an AIBrix class may give its pools (ServingClassAIBrix.Autoscaler).
const (
	// AIBrixAutoscalerNone keeps the pool's own autoscaling (HPA or KEDA).
	AIBrixAutoscalerNone = "None"
	AIBrixAutoscalerHPA  = "HPA"
	AIBrixAutoscalerKPA  = "KPA"
	AIBrixAutoscalerAPA  = "APA"
)

// ServingClassAIBrix configures an aibrix class.
type ServingClassAIBrix struct {
	// adapters turns a pool's spec.adapters into AIBrix ModelAdapters: vLLM loads them at run time
	// and each is routed to only the replicas that loaded it.
	// +optional
	Adapters bool `json:"adapters,omitempty"`

	// autoscaler scales the pool with an AIBrix PodAutoscaler of this strategy in place of the
	// pool's HPA; None keeps the pool's own (HPA or KEDA). A pool scaled by queue depth (KEDA)
	// cannot take one: two autoscalers on one Deployment fight.
	// +kubebuilder:validation:Enum=None;HPA;KPA;APA
	// +kubebuilder:default=None
	// +optional
	Autoscaler string `json:"autoscaler,omitempty"`

	// kvCache moves a pool's KV cache past GPU memory with AIBrix's offloading connector in vLLM:
	// blocks evicted from the GPU are kept in host memory, and optionally on a volume the pool's
	// replicas share, so a prompt prefix seen before is not computed again.
	// +optional
	KVCache *ServingClassAIBrixKVCache `json:"kvCache,omitempty"`
}

// ServingClassAIBrixKVCache configures AIBrix's KV cache offloading for a class's pools.
type ServingClassAIBrixKVCache struct {
	// engineImage is a vLLM image with AIBrix's KV cache package installed (aibrix-kvcache
	// 0.8 or later, whose connector vLLM loads by module path), such as the one
	// images/vllm-aibrix-kvcache builds. It replaces the operator's vLLM image for the class's
	// pools, which has no such package.
	// +kubebuilder:validation:MinLength=1
	// +required
	EngineImage string `json:"engineImage"`

	// hostMemoryGiB is each replica's KV cache in host memory (AIBrix's L1); the pool's memory
	// request and limit grow by it.
	// +kubebuilder:validation:Minimum=1
	// +required
	HostMemoryGiB int32 `json:"hostMemoryGiB"`

	// shared adds a KV cache on a volume each of the pool's replicas mounts (AIBrix's shared
	// file system backend, SHFS): blocks one replica computed are read by the others, and survive
	// a replica's restart. The operator makes the volume's claim, one per pool.
	// +optional
	Shared *ServingClassAIBrixSharedKVCache `json:"shared,omitempty"`
}

// ServingClassAIBrixSharedKVCache is a pool's shared KV cache volume.
type ServingClassAIBrixSharedKVCache struct {
	// size is each pool's volume.
	// +required
	Size resource.Quantity `json:"size"`

	// storageClassName is the volume's StorageClass; unset is the cluster's default.
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`

	// accessMode is the claim's: ReadWriteMany (replicas on several nodes share it; a file store
	// such as GKE's Filestore or NFS) or ReadWriteOnce (one node's replicas).
	// +kubebuilder:validation:Enum=ReadWriteMany;ReadWriteOnce
	// +kubebuilder:default=ReadWriteMany
	// +optional
	AccessMode string `json:"accessMode,omitempty"`

	// ingestion is which blocks of host memory go to the volume: Hot (read more than once,
	// AIBrix's default), All (every block, so a replica finds what another computed once), or
	// Evicted (only what host memory evicts).
	// +kubebuilder:validation:Enum=Hot;All;Evicted
	// +kubebuilder:default=Hot
	// +optional
	Ingestion string `json:"ingestion,omitempty"`
}

// ServingClassSpec names a serving provider and its parameters.
// +kubebuilder:validation:XValidation:rule="self.provider == oldSelf.provider",message="provider is immutable"
// +kubebuilder:validation:XValidation:rule="(self.provider == 'aibrix') == has(self.aibrix)",message="set exactly the block matching provider: aibrix"
// +kubebuilder:validation:XValidation:rule="(self.provider == 'nim') == has(self.nim)",message="set exactly the block matching provider: nim"
type ServingClassSpec struct {
	// provider serves the class's pools: aibrix (AIBrix's controllers beside the pool's vLLM
	// Deployment) or nim (NVIDIA's NIM Operator, running the pool's NIM image). Immutable.
	// +kubebuilder:validation:Enum=aibrix;nim
	// +required
	Provider string `json:"provider"`

	// aibrix configures an aibrix class.
	// +optional
	AIBrix *ServingClassAIBrix `json:"aibrix,omitempty"`

	// nim configures a nim class.
	// +optional
	NIM *ServingClassNIM `json:"nim,omitempty"`
}

// ServingClassStatus says whether the class's provider is installed here.
type ServingClassStatus struct {
	// conditions: Ready is True when the APIs the class turns on are served here (aibrix: the
	// ModelAdapter API for adapters, the PodAutoscaler API for an autoscaler; nim: the NIMService
	// API).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// observedGeneration is the generation Ready was computed for.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Provider",type=string,JSONPath=`.spec.provider`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ServingClass names how a ModelPool (spec.serving.className) is served beyond its engine, the
// way a StorageClass names a provisioner. A platform admin writes it; it is Ready only on a
// cluster where its provider is installed.
type ServingClass struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec names the provider and its parameters.
	// +required
	Spec ServingClassSpec `json:"spec"`

	// status says whether the provider is installed here.
	// +optional
	Status ServingClassStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ServingClassList contains a list of ServingClass.
type ServingClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ServingClass `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ServingClass{}, &ServingClassList{})
		return nil
	})
}
