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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Pipeline providers a PipelineClass names (PipelineClassSpec.Provider).
const (
	// PipelineProviderArgo runs builds on the platform's Argo Workflows, as a build that names
	// no class does.
	PipelineProviderArgo = "argo-workflows"
	// PipelineProviderKubeflow runs builds as Kubeflow Pipelines runs, over its REST API.
	PipelineProviderKubeflow = "kubeflow-pipelines"
)

// PipelineClassKubeflow configures a kubeflow-pipelines class.
type PipelineClassKubeflow struct {
	// endpoint is the Kubeflow Pipelines API server's base URL, e.g.
	// http://ml-pipeline.kubeflow.svc:8888. Standalone Kubeflow Pipelines has no authentication:
	// keep it reachable only from the operator (hack/kind/install-kfp.sh's NetworkPolicy).
	// Immutable: builds find their runs at it, and a build would submit again elsewhere.
	// +kubebuilder:validation:Pattern=`^https?://[^/]+(/.*)?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="endpoint is immutable: builds find their runs there"
	// +kubebuilder:validation:MaxLength=2048
	// +required
	Endpoint string `json:"endpoint"`

	// namespace is where Kubeflow runs its pipelines' pods. The operator makes each tenant's Kueue
	// LocalQueue there, and the fallback queue for builds with no tenant, so a build's pods are
	// admitted against its tenant's quota. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="namespace is immutable"
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:default=kubeflow
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// parameters are run parameters every build on the class gets, where its pipeline declares
	// them: what differs by cluster rather than by build, such as bucket and
	// object_store_endpoint for the reference pipelines (hack/kfp). A build's own parameters win.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Parameters map[string]string `json:"parameters,omitempty"`
}

// PipelineClassSpec names a pipeline provider and its parameters.
// +kubebuilder:validation:XValidation:rule="self.provider == oldSelf.provider",message="provider is immutable"
// +kubebuilder:validation:XValidation:rule="(self.provider == 'kubeflow-pipelines') == has(self.kubeflowPipelines)",message="set kubeflowPipelines exactly when provider is kubeflow-pipelines"
type PipelineClassSpec struct {
	// provider runs the class's builds: argo-workflows (the platform's Argo) or
	// kubeflow-pipelines. Immutable.
	// +kubebuilder:validation:Enum=argo-workflows;kubeflow-pipelines
	// +required
	Provider string `json:"provider"`

	// kubeflowPipelines configures a kubeflow-pipelines class.
	// +optional
	KubeflowPipelines *PipelineClassKubeflow `json:"kubeflowPipelines,omitempty"`
}

// PipelineClassStatus says whether the class's provider answers here.
type PipelineClassStatus struct {
	// conditions: Ready is True when the provider answers (argo-workflows: the Workflow API is
	// served; kubeflow-pipelines: its API server's health check passes).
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

// PipelineClass names the engine a ModelBuild (spec.pipelineClassName) runs on, the way a
// StorageClass names a provisioner. A platform admin writes it; it is Ready only where its engine
// answers.
type PipelineClass struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec names the provider and its parameters.
	// +required
	Spec PipelineClassSpec `json:"spec"`

	// status says whether the provider answers here.
	// +optional
	Status PipelineClassStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// PipelineClassList contains a list of PipelineClass.
type PipelineClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []PipelineClass `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &PipelineClass{}, &PipelineClassList{})
		return nil
	})
}
