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

// ToolBindingToolRef identifies the tool resource this binding brokers credentials for.
type ToolBindingToolRef struct {
	// kind identifies the tool resource type. UTCP is a tool provider described by a UTCP
	// manual (spec.utcp.manualURL) rather than a Kubernetes object; name is then the
	// provider's local name.
	// +kubebuilder:validation:Enum=RemoteMCPServer;MCPServer;Service;UTCP
	// +required
	Kind string `json:"kind"`
	// name is the tool resource's name.
	// +required
	Name string `json:"name"`
}

// ToolBindingUTCP locates a UTCP tool provider (row 7, M13b): a manual the operator fetches,
// validates (http call templates only) and records on status.tools; the harness receives the
// manual URL as the tool endpoint and calls the tools the manual describes.
type ToolBindingUTCP struct {
	// manualURL is the http(s) URL of the provider's UTCP manual.
	// +kubebuilder:validation:Pattern=`^https?://`
	// +required
	ManualURL string `json:"manualURL"`
}

// ToolKindUTCP is ToolBindingToolRef.Kind's and ToolSpec.Kind's value for a UTCP provider.
const ToolKindUTCP = "UTCP"

// ToolBindingSpec defines the desired state of ToolBinding — links an agent to a tool and
// its brokered credential source: a projected Secret (secret), an operator-created
// ExternalSecret (external, M17), or SPIFFE workload identity via the shared gateway
// (spiffe, M21).
// +kubebuilder:validation:XValidation:rule="!has(self.credentialSource) || self.credentialSource != 'spiffe' || has(self.spiffe)",message="spiffe is required when credentialSource is spiffe"
// +kubebuilder:validation:XValidation:rule="self.toolRef.kind != 'UTCP' || has(self.utcp)",message="utcp.manualURL is required when toolRef.kind is UTCP"
// +kubebuilder:validation:XValidation:rule="self.toolRef.kind == 'UTCP' || !has(self.utcp)",message="utcp applies to toolRef.kind UTCP only"
type ToolBindingSpec struct {
	// agentRef names the ManagedAgent this binding applies to.
	// +required
	AgentRef string `json:"agentRef"`

	// toolRef identifies the bound tool.
	// +required
	ToolRef ToolBindingToolRef `json:"toolRef"`

	// credentialSource selects how the tool credential is obtained. "external" (M17)
	// brokers via an operator-created ExternalSecret — see externalRef. "spiffe" (M21)
	// routes the tool through the shared agentgateway, whose backend leg authenticates to
	// the tool with the gateway's own X.509-SVID over mTLS — no Secret exists on this path;
	// see spiffe.
	// +kubebuilder:validation:Enum=secret;spiffe;external
	// +kubebuilder:default=secret
	// +optional
	CredentialSource string `json:"credentialSource,omitempty"`

	// secretRef names the Secret holding the tool credential, for credentialSource=secret.
	// +optional
	SecretRef string `json:"secretRef,omitempty"`

	// externalRef selects the remote key an External Secrets Operator SecretStore
	// resolves, for credentialSource=external. Required when credentialSource=external.
	// +optional
	ExternalRef *ToolBindingExternalRef `json:"externalRef,omitempty"`

	// spiffe describes the tool's SPIFFE mTLS upstream, for credentialSource=spiffe.
	// Required when credentialSource=spiffe.
	// +optional
	Spiffe *ToolBindingSpiffe `json:"spiffe,omitempty"`

	// utcp locates the UTCP manual for toolRef.kind UTCP.
	// +optional
	UTCP *ToolBindingUTCP `json:"utcp,omitempty"`
}

// ToolBindingSpiffe is credentialSource=spiffe's upstream description. The operator renders
// it into an AgentgatewayBackend + AgentgatewayPolicy (backend.tls.certificateSource=SPIFFE)
// + HTTPRoute on the shared Gateway, and publishes the resulting gateway URL as
// status.endpoint. Identity granularity is per gateway, not per agent: the upstream sees the
// gateway's own SPIFFE ID on every call (see internal/controller/toolbinding_controller.go's
// reconcileSpiffeCredential).
type ToolBindingSpiffe struct {
	// url is the tool's mTLS endpoint, e.g.
	// https://memory-mcp.agentidp-system.svc.cluster.local:8443/mcp/<ns>/<binding>. Its
	// host and port become the gateway backend; its path is what the gateway route rewrites
	// to.
	// +kubebuilder:validation:Pattern=`^https://[^/:]+(:[0-9]+)?(/.*)?$`
	// +required
	URL string `json:"url"`

	// serverID is the SPIFFE ID the tool must present — the gateway rejects the connection
	// when the upstream's SVID does not carry it.
	// +kubebuilder:validation:Pattern=`^spiffe://[^/]+/.+$`
	// +required
	ServerID string `json:"serverID"`
}

// ToolBindingExternalRef is credentialSource=external's remote-key selector — the operator
// projects this into an ExternalSecret's spec.data[0].remoteRef (see
// internal/controller/toolbinding_controller.go's reconcileExternalCredential).
type ToolBindingExternalRef struct {
	// secretStoreRef names the (namespace-scoped) SecretStore this binding's ExternalSecret
	// resolves against. Defaults to this chart's own SecretStore
	// (charts/agent-idp/values.yaml's externalSecrets.storeName,
	// internal/controller.defaultSecretStoreRef — kept in sync by hand) when empty; a
	// tenant namespace other than this chart's release namespace needing its own store must
	// provision one of that name itself (SecretStore is namespace-scoped, so this chart's
	// one copy only ever serves its own namespace — see values.yaml's externalSecrets doc).
	// +optional
	SecretStoreRef string `json:"secretStoreRef,omitempty"`

	// key is the remote secret's key/path in the SecretStore's backend.
	// +required
	Key string `json:"key"`

	// property optionally selects one field within a structured (e.g. JSON) remote secret.
	// +optional
	Property string `json:"property,omitempty"`

	// version pins a specific version/generation of the remote secret, for backends that
	// support versioning. Omitted means "latest" on most real backends — but note ESO's own
	// built-in "fake" provider (used for local/kind/e2e testing, see
	// charts/agent-idp/dev-values.yaml) requires an EXACT version match whenever its
	// configured data carries one, so a fake-provider SecretStore's entries and every
	// externalRef resolving against them must set the identical version string, found live
	// building the M17 e2e gate.
	// +optional
	Version string `json:"version,omitempty"`

	// refreshInterval sets how often ESO re-polls the backend for this key (a Go duration
	// string, e.g. "1h", "5m"; ESO's own default is 1h when this is left empty). Without a
	// real refresh interval, rotation at the backend never propagates to the materialized
	// Secret — a short value here is how the M17 e2e gate proves rotation actually works.
	// +optional
	RefreshInterval string `json:"refreshInterval,omitempty"`
}

// ToolBindingStatus defines the observed state of ToolBinding.
type ToolBindingStatus struct {
	// observedGeneration is the .metadata.generation last fully reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// credentialSecret names the operator-owned Secret projected from spec.secretRef
	// (credentialSource=secret) — never the user's own Secret directly, so rotation of
	// the source Secret and the projected copy stay decoupled.
	// +optional
	CredentialSecret string `json:"credentialSecret,omitempty"`

	// endpoint is the gateway-fronted URL a credentialSource=spiffe tool is reachable at
	// (plain HTTP to the gateway; mTLS with SVIDs from the gateway to the tool). For
	// toolRef.kind=RemoteMCPServer it is also patched into the RemoteMCPServer's spec.url.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// childResources lists operator-managed resources this binding touches (the
	// projected credential Secret; for toolRef.kind=RemoteMCPServer, the adopted
	// RemoteMCPServer whose spec.headersFrom this binding patches).
	// +optional
	ChildResources []ChildResourceStatus `json:"childResources,omitempty"`

	// tools lists the tool names a toolRef.kind=UTCP manual declares, as of the last fetch.
	// +optional
	Tools []string `json:"tools,omitempty"`

	// conditions represent the current state of the ToolBinding resource. See
	// toolbinding_controller.go for the Bound/CredentialReady/Ready taxonomy.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Agent",type=string,JSONPath=`.spec.agentRef`
// +kubebuilder:printcolumn:name="Tool",type=string,JSONPath=`.spec.toolRef.name`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`

// ToolBinding is the Schema for the toolbindings API
type ToolBinding struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ToolBinding
	// +required
	Spec ToolBindingSpec `json:"spec"`

	// status defines the observed state of ToolBinding
	// +optional
	Status ToolBindingStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ToolBindingList contains a list of ToolBinding
type ToolBindingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ToolBinding `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ToolBinding{}, &ToolBindingList{})
		return nil
	})
}
