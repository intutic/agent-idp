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

// Pipeline providers a PipelineClass names (PipelineClassSpec.Provider).
const (
	// PipelineProviderArgo runs builds on the platform's Argo Workflows, as a build that names
	// no class does.
	PipelineProviderArgo = "argo-workflows"
	// PipelineProviderKubeflow runs builds as Kubeflow Pipelines runs, over its REST API.
	PipelineProviderKubeflow = "kubeflow-pipelines"
	// PipelineProviderKueueJob runs a build as one Kubernetes Job that Kueue admits, on this
	// cluster or, through MultiKueue, on another of the fleet's (M23j).
	PipelineProviderKueueJob = "kueue-job"
)

// PipelineClassKubeflow configures a kubeflow-pipelines class: a standalone Kubeflow Pipelines by
// endpoint, or Open Data Hub's or OpenShift AI's Data Science Pipelines by its application.
//
// +kubebuilder:validation:XValidation:rule="has(self.endpoint) != has(self.dataSciencePipelinesApplication)",message="set exactly one of endpoint or dataSciencePipelinesApplication"
// +kubebuilder:validation:XValidation:rule="has(self.dataSciencePipelinesApplication) == has(oldSelf.dataSciencePipelinesApplication)",message="dataSciencePipelinesApplication cannot be added or removed: builds find their runs there"
type PipelineClassKubeflow struct {
	// endpoint is the Kubeflow Pipelines API server's base URL, e.g.
	// http://ml-pipeline.kubeflow.svc:8888. Standalone Kubeflow Pipelines has no authentication:
	// keep it reachable only from the operator (hack/kind/install-kfp.sh's NetworkPolicy).
	// Immutable: builds find their runs at it, and a build would submit again elsewhere.
	// +kubebuilder:validation:Pattern=`^https?://[^/]+(/.*)?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="endpoint is immutable: builds find their runs there"
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// dataSciencePipelinesApplication names a DataSciencePipelinesApplication in namespace, whose
	// pipeline server (Open Data Hub's or OpenShift AI's Data Science Pipelines) runs the class's
	// builds. The operator calls its kube-rbac-proxy (https://ds-pipeline-<name>.<namespace>.svc:8443)
	// with its own ServiceAccount's token, trusting OpenShift's service CA; its ClusterRole allows
	// datasciencepipelinesapplications/api. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="dataSciencePipelinesApplication is immutable: builds find their runs there"
	// +kubebuilder:validation:MaxLength=63
	// +optional
	DataSciencePipelinesApplication string `json:"dataSciencePipelinesApplication,omitempty"`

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
// +kubebuilder:validation:XValidation:rule="(self.provider == 'kueue-job') == has(self.kueueJob)",message="set kueueJob exactly when provider is kueue-job"
type PipelineClassSpec struct {
	// provider runs the class's builds: argo-workflows (the platform's Argo),
	// kubeflow-pipelines, or kueue-job (one Job per build, admitted by Kueue, optionally on
	// another cluster through MultiKueue). Immutable.
	// +kubebuilder:validation:Enum=argo-workflows;kubeflow-pipelines;kueue-job
	// +required
	Provider string `json:"provider"`

	// kubeflowPipelines configures a kubeflow-pipelines class.
	// +optional
	KubeflowPipelines *PipelineClassKubeflow `json:"kubeflowPipelines,omitempty"`

	// kueueJob configures a kueue-job class.
	// +optional
	KueueJob *PipelineClassKueueJob `json:"kueueJob,omitempty"`
}

// PipelineClassKueueJob configures a kueue-job class: each pipeline a build may name is one
// container, run as a suspended batch/v1 Job in its tenant's Kueue queue. A build's parameters
// reach the container as PARAM_<NAME> environment variables (method as PARAM_METHOD,
// export-prefix as PARAM_EXPORT_PREFIX).
// On the struct, since a field rule never runs once omitempty drops a false multiKueue.
// +kubebuilder:validation:XValidation:rule="has(self.multiKueue) == has(oldSelf.multiKueue) && (!has(self.multiKueue) || self.multiKueue == oldSelf.multiKueue)",message="multiKueue is immutable"
type PipelineClassKueueJob struct {
	// namespace is where the Jobs are made and, through MultiKueue, where they run on the cluster
	// that admits them, which needs the same namespace, LocalQueue and the Secrets the containers
	// read. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="namespace is immutable"
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:default=agentidp-pipelines
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// multiKueue dispatches the class's Jobs to the fleet's clusters through Kueue's MultiKueue:
	// they are queued in their tenant's MultiKueue queue (tenant-<name>-mk), whose admission check
	// sends each to a cluster that admits it, and its status comes back here. Requires a Kueue
	// manager configured for MultiKueue (docs/guides/pipeline-classes.md). Immutable.
	// +optional
	MultiKueue bool `json:"multiKueue,omitempty"`

	// pipelines are the pipelines this class runs, by the name a ModelBuild's pipelineRef gives.
	// A build naming another is refused, as is an openrl build (spec.rl) naming one without
	// rlServer, or a build without spec.rl naming one with it.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +required
	Pipelines []KueueJobPipeline `json:"pipelines"`
}

// KueueJobPipeline is one pipeline of a kueue-job class: the container its Job runs.
type KueueJobPipeline struct {
	// name is the pipelineRef a ModelBuild gives.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`

	// image is the container image.
	// +kubebuilder:validation:MinLength=1
	// +required
	Image string `json:"image"`

	// command is the container's entrypoint.
	// +optional
	Command []string `json:"command,omitempty"`

	// args are the entrypoint's arguments.
	// +optional
	Args []string `json:"args,omitempty"`

	// env adds environment variables, such as the object store's credentials from a Secret,
	// which must exist where the Job runs.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// resources are the container's requests and limits: what Kueue admits the Job against.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// rlServer makes this an openrl pipeline: the Job's one pod runs an OpenRL server (a native
	// sidecar bound to 127.0.0.1), then the build's spec.rl loop against it (an init container),
	// then this pipeline's container, which publishes the adapter the loop saved from /data
	// (read-only). The three share an emptyDir; the pod gets no service-account token.
	// +optional
	RLServer *KueueJobRLServer `json:"rlServer,omitempty"`
}

// KueueJobRLServer is an openrl pipeline's OpenRL server and the loop's resources.
type KueueJobRLServer struct {
	// image is the OpenRL server image.
	// +kubebuilder:validation:MinLength=1
	// +required
	Image string `json:"image"`

	// resources are the server's requests and limits.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// loopResources are the RL loop's requests and limits.
	// +optional
	LoopResources corev1.ResourceRequirements `json:"loopResources,omitempty"`

	// dataSize caps the emptyDir the server keeps the base model and checkpoints on.
	// +kubebuilder:default="20Gi"
	// +optional
	DataSize *resource.Quantity `json:"dataSize,omitempty"`
}

// PipelineClassStatus says whether the class's provider answers here.
type PipelineClassStatus struct {
	// conditions: Ready is True when the provider answers (argo-workflows: the Workflow API is
	// served; kubeflow-pipelines: its API server's health check passes; kueue-job: Kueue's API
	// is served, and with multiKueue its MultiKueue API).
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
