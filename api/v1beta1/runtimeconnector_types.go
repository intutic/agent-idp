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

// RuntimeConnectorType names the agent product a connector serves.
// +kubebuilder:validation:Enum=Multica
type RuntimeConnectorType string

const (
	// RuntimeConnectorMultica connects to a Multica server as a runtime: its tasks run as turns
	// of the platform's agents (docs/guides/multica-runtime.md).
	RuntimeConnectorMultica RuntimeConnectorType = "Multica"
)

// RuntimeConnectorCredentialKey is the key the credentialsSecretRef Secret carries.
const RuntimeConnectorCredentialKey = "token"

// RuntimeConnectorSpec defines the desired state of RuntimeConnector.
type RuntimeConnectorSpec struct {
	// type is the product the connector serves.
	// +required
	Type RuntimeConnectorType `json:"type"`

	// endpoint is the product server's base URL, e.g. https://multica.example.com.
	// +kubebuilder:validation:Pattern=`^https?://[^/?#\s]+(/[^?#\s]*)?$`
	// +kubebuilder:validation:MaxLength=2048
	// +required
	Endpoint string `json:"endpoint"`

	// workspaceID is the product workspace the runtimes register in.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	WorkspaceID string `json:"workspaceID"`

	// credentialsSecretRef names a Secret in this namespace whose "token" key holds the
	// connector's credential at the product (for Multica, a personal access token of a member of
	// the workspace). It reaches the connector as an environment variable from the Secret, never
	// as a literal in a pod spec.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	CredentialsSecretRef string `json:"credentialsSecretRef"`

	// runtimes are the runtimes the connector registers, each served by one ManagedAgent in
	// this namespace: a task the product gives a runtime runs as a turn of its agent.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=name
	// +required
	Runtimes []ConnectorRuntime `json:"runtimes"`

	// concurrency is how many tasks each replica of the connector runs at once, across its
	// runtimes.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	// +kubebuilder:default=4
	// +optional
	Concurrency int32 `json:"concurrency,omitempty"`

	// replicas is how many connector processes serve the runtimes. They share one daemon id
	// (the object's), register the same runtimes and claim tasks independently: the server hands
	// each task to one claim, and registering again leaves a running task with the process that
	// runs it.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=8
	// +kubebuilder:default=1
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// allowRemoteMCP hands a task's remote MCP servers (its agent's mcp_config, http servers
	// only, with their headers) to its turn as tools. The agent's guardrail egress allowlist
	// still decides which of them its sandbox reaches.
	// +optional
	AllowRemoteMCP bool `json:"allowRemoteMCP,omitempty"`
}

// ConnectorRuntime is one runtime a connector registers.
type ConnectorRuntime struct {
	// name is the runtime's name at the product (shown where its agents are chosen).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +required
	Name string `json:"name"`

	// agentRef names the ManagedAgent (this namespace) that runs the runtime's tasks. An agent
	// with sandbox.scope session runs each of the product's conversations in its own sandbox.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	AgentRef string `json:"agentRef"`
}

// ConnectorRuntimeStatus is what the product registered a runtime as.
type ConnectorRuntimeStatus struct {
	// name is the runtime's name (spec.runtimes[].name).
	Name string `json:"name"`
	// id is the product's id for the runtime.
	// +optional
	ID string `json:"id,omitempty"`
}

// RuntimeConnectorStatus defines the observed state of RuntimeConnector. The operator writes
// observedGeneration and the Ready condition; the connector itself writes the rest.
type RuntimeConnectorStatus struct {
	// observedGeneration is the spec generation the operator last rendered.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// conditions: Ready (operator: every agent resolves and the connector runs) and Registered
	// (connector: the product accepted its runtimes).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// runtimes are the registered runtimes and their ids at the product.
	// +listType=map
	// +listMapKey=name
	// +optional
	Runtimes []ConnectorRuntimeStatus `json:"runtimes,omitempty"`

	// activeTasks is how many tasks the connector is running.
	// +optional
	ActiveTasks int32 `json:"activeTasks,omitempty"`

	// lastHeartbeat is when the product last acknowledged the connector's heartbeat (written at
	// most once a minute).
	// +optional
	LastHeartbeat *metav1.Time `json:"lastHeartbeat,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Endpoint",type=string,JSONPath=`.spec.endpoint`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Registered",type=string,JSONPath=`.status.conditions[?(@.type=="Registered")].status`
// +kubebuilder:printcolumn:name="Active",type=integer,JSONPath=`.status.activeTasks`

// RuntimeConnector runs a connector that serves an agent product's runtime protocol from the
// platform: the product hands it tasks, and each runs as a turn of a ManagedAgent, in the
// agent's sandbox, through the gateway, with the platform's guardrails and metering.
type RuntimeConnector struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of RuntimeConnector
	// +required
	Spec RuntimeConnectorSpec `json:"spec"`

	// status defines the observed state of RuntimeConnector
	// +optional
	Status RuntimeConnectorStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// RuntimeConnectorList contains a list of RuntimeConnector
type RuntimeConnectorList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []RuntimeConnector `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &RuntimeConnector{}, &RuntimeConnectorList{})
		return nil
	})
}
