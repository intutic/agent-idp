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

// LabelPlacedByHub marks a spoke's copy of an agent the hub placed there; the spoke's reporter
// reports only these.
const LabelPlacedByHub = "platform.agentidp.io/placed-by-hub"

// MaxReportedUsage bounds a member's usage report: 25 hours (24 closed and the current one) of
// seven meters.
const MaxReportedUsage = 176

// ReportedUsage is one hour of one billing-authoritative meter as a member cluster metered an
// agent's copy there. A member reports the current hour too, which grows until it closes.
type ReportedUsage struct {
	// bucketStart is the hour's start, on the hour, in UTC.
	// +kubebuilder:validation:XValidation:rule="self > timestamp(0)",message="must be an RFC 3339 time"
	// +required
	BucketStart metav1.Time `json:"bucketStart"`
	// meter is the metered quantity.
	// +kubebuilder:validation:Enum=tokens_in;tokens_out;usd_cost;sandbox_seconds;a2a_calls;vendor_requests;vendor_bytes
	// +required
	Meter string `json:"meter"`
	// value is the hour's total.
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="isQuantity(self)",message="must be a quantity"
	// +required
	Value resource.Quantity `json:"value"`
}

// PlacedAgentReportSpec is a member cluster's account of its copy of one placed agent.
type PlacedAgentReportSpec struct {
	// agentNamespace and agentName name the agent, the same on the hub and the spoke.
	// +kubebuilder:validation:MinLength=1
	// +required
	AgentNamespace string `json:"agentNamespace"`
	// +kubebuilder:validation:MinLength=1
	// +required
	AgentName string `json:"agentName"`

	// observedGeneration is the spoke agent's status.observedGeneration.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// phase is the spoke agent's status.phase.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Phase string `json:"phase,omitempty"`
	// endpoint is the spoke agent's status.endpoint.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// conditions are the spoke agent's status.conditions.
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:XValidation:rule="self.all(c, c.lastTransitionTime > timestamp(0))",message="lastTransitionTime must be an RFC 3339 time"
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// operatorVersion is the version of the spoke's operator.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	OperatorVersion string `json:"operatorVersion,omitempty"`
	// reportTime is when the spoke wrote this report.
	// +kubebuilder:validation:XValidation:rule="self > timestamp(0)",message="must be an RFC 3339 time"
	// +required
	ReportTime metav1.Time `json:"reportTime"`

	// usage is the spoke's metered usage of the agent, by hour and meter, over the last 25 hours.
	// Empty where the spoke runs no metering.
	// +kubebuilder:validation:MaxItems=176
	// +listType=atomic
	// +optional
	Usage []ReportedUsage `json:"usage,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:printcolumn:name="Agent",type=string,JSONPath=`.spec.agentName`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.spec.phase`
// +kubebuilder:printcolumn:name="Reported",type=date,JSONPath=`.spec.reportTime`

// PlacedAgentReport is written by a member cluster, into its own namespace on the hub, to report
// the full status of a placed agent's copy there (Fleet v2 F3). It is the cluster's word, not the
// hub's: the hub bounds it, checks it names the agent it is filed under, and shows it on the
// agent's status.placement, but never decides anything from it.
type PlacedAgentReport struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec is the report.
	// +required
	Spec PlacedAgentReportSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// PlacedAgentReportList contains a list of PlacedAgentReport
type PlacedAgentReportList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []PlacedAgentReport `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &PlacedAgentReport{}, &PlacedAgentReportList{})
		return nil
	})
}
