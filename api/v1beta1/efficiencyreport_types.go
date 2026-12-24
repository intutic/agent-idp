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

const (
	// ConditionEvaluated is True when an EfficiencyReport's target could be judged, and False with
	// one of the reasons below when it could not.
	ConditionEvaluated = "Evaluated"

	ReasonNoTrafficSignal     = "NoTrafficSignal"
	ReasonNoUtilizationSource = "NoUtilizationSource"
	ReasonWindowNotElapsed    = "WindowNotElapsed"
	ReasonSourceUnavailable   = "SourceUnavailable"
)

// EfficiencyFindingType names what a finding is about.
// +kubebuilder:validation:Enum=IdlePool;OverProvisionedReplicas;UnderProvisioned;IdleSandboxTime;IdleWarmPool;OversizedRequests;UndersizedRequests;OversizedAccelerator;IdleAcceleratorCapacity;MissingRuntimeOverhead;IdleCluster;OversizedWarmPool;UndersizedWarmPool;CostlierThanExternal
type EfficiencyFindingType string

const (
	FindingIdlePool                EfficiencyFindingType = "IdlePool"
	FindingOverProvisionedReplicas EfficiencyFindingType = "OverProvisionedReplicas"
	FindingUnderProvisioned        EfficiencyFindingType = "UnderProvisioned"
	FindingIdleSandboxTime         EfficiencyFindingType = "IdleSandboxTime"
	FindingIdleWarmPool            EfficiencyFindingType = "IdleWarmPool"
	FindingOversizedRequests       EfficiencyFindingType = "OversizedRequests"
	FindingUndersizedRequests      EfficiencyFindingType = "UndersizedRequests"
	FindingOversizedAccelerator    EfficiencyFindingType = "OversizedAccelerator"
	FindingIdleAcceleratorCapacity EfficiencyFindingType = "IdleAcceleratorCapacity"
	FindingMissingRuntimeOverhead  EfficiencyFindingType = "MissingRuntimeOverhead"
	FindingIdleCluster             EfficiencyFindingType = "IdleCluster"
	FindingOversizedWarmPool       EfficiencyFindingType = "OversizedWarmPool"
	FindingUndersizedWarmPool      EfficiencyFindingType = "UndersizedWarmPool"
	FindingCostlierThanExternal    EfficiencyFindingType = "CostlierThanExternal"
)

// EfficiencyConfidence is how sure a finding is.
// +kubebuilder:validation:Enum=High;Medium;Low
type EfficiencyConfidence string

const (
	ConfidenceHigh   EfficiencyConfidence = "High"
	ConfidenceMedium EfficiencyConfidence = "Medium"
	ConfidenceLow    EfficiencyConfidence = "Low"
)

// EfficiencyCostSource is where a report's money figures come from.
// +kubebuilder:validation:Enum=None;OpenCost;Kubecost
type EfficiencyCostSource string

const (
	CostSourceNone     EfficiencyCostSource = "None"
	CostSourceOpenCost EfficiencyCostSource = "OpenCost"
	CostSourceKubecost EfficiencyCostSource = "Kubecost"
)

// EfficiencyTargetRef names the object a report is about.
type EfficiencyTargetRef struct {
	// kind is the object's kind.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Kind string `json:"kind"`
	// namespace is the object's namespace, absent for a cluster-scoped object.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// name is the object's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
}

// EfficiencyReportSpec says what a report is about.
type EfficiencyReportSpec struct {
	// targetRef is the object the report judges.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="targetRef is immutable"
	// +required
	TargetRef EfficiencyTargetRef `json:"targetRef"`
	// cluster is set by a member cluster on a report it writes on the hub, and absent on a local one.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Cluster string `json:"cluster,omitempty"`
}

// EfficiencyEvidence is one measured value behind a finding, already formatted with its unit.
type EfficiencyEvidence struct {
	// name is the value's name, in lowerCamelCase.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name"`
	// value is the measured value.
	// +kubebuilder:validation:MaxLength=128
	// +required
	Value string `json:"value"`
}

// EfficiencyFinding is one way the target could be sized or run better.
type EfficiencyFinding struct {
	// type is what the finding is about.
	// +required
	Type EfficiencyFindingType `json:"type"`
	// summary is the finding in one sentence.
	// +kubebuilder:validation:MaxLength=300
	// +required
	Summary string `json:"summary"`
	// confidence is how sure the finding is.
	// +required
	Confidence EfficiencyConfidence `json:"confidence"`
	// window is how much history the finding was judged on.
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="must be a positive duration"
	// +required
	Window metav1.Duration `json:"window"`
	// evidence is what was measured.
	// +kubebuilder:validation:MaxItems=12
	// +listType=atomic
	// +optional
	Evidence []EfficiencyEvidence `json:"evidence,omitempty"`
	// monthlySavings is the estimated saving in USD per 730-hour month, absent when it is not known.
	// +kubebuilder:validation:XValidation:rule="isQuantity(string(self))",message="must be a quantity"
	// +optional
	MonthlySavings *resource.Quantity `json:"monthlySavings,omitempty"`
	// patch is a JSON merge patch for the target, for a person to review and apply. The operator
	// applies one itself only where it was told to (efficiency.apply), on an object whose owner
	// asked for it, and never one from a report it reads.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Patch string `json:"patch,omitempty"`
	// firstObserved is when the finding first appeared.
	// +kubebuilder:validation:XValidation:rule="self > timestamp(0)",message="must be an RFC 3339 time"
	// +required
	FirstObserved metav1.Time `json:"firstObserved"`
}

// EfficiencyCandidate is a state that becomes a finding if it lasts, for the sources that keep no
// history.
type EfficiencyCandidate struct {
	// type is the finding it would become.
	// +required
	Type EfficiencyFindingType `json:"type"`
	// key tells apart several candidates of one type, such as accelerator classes.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Key string `json:"key,omitempty"`
	// since is when the state was first seen.
	// +kubebuilder:validation:XValidation:rule="self > timestamp(0)",message="must be an RFC 3339 time"
	// +required
	Since metav1.Time `json:"since"`
}

// EfficiencyReportStatus is the latest judgement of the target. It carries no time of evaluation:
// that would write every report on every cycle.
type EfficiencyReportStatus struct {
	// costSource is where the money figures come from.
	// +optional
	CostSource EfficiencyCostSource `json:"costSource,omitempty"`
	// monthlyCost is the target's cost in USD per 730-hour month, absent when it is not known.
	// +kubebuilder:validation:XValidation:rule="isQuantity(string(self))",message="must be a quantity"
	// +optional
	MonthlyCost *resource.Quantity `json:"monthlyCost,omitempty"`
	// costPerMillionTokens is what a model pool cost in USD for each million tokens it read or wrote,
	// over the idle window; absent when the cost or the tokens are not known.
	// +kubebuilder:validation:XValidation:rule="isQuantity(string(self))",message="must be a quantity"
	// +optional
	CostPerMillionTokens *resource.Quantity `json:"costPerMillionTokens,omitempty"`
	// monthlySavings is the sum of the findings' savings, absent when none is known.
	// +kubebuilder:validation:XValidation:rule="isQuantity(string(self))",message="must be a quantity"
	// +optional
	MonthlySavings *resource.Quantity `json:"monthlySavings,omitempty"`
	// findings are the open findings, the most valuable first.
	// +kubebuilder:validation:MaxItems=8
	// +listType=atomic
	// +optional
	Findings []EfficiencyFinding `json:"findings,omitempty"`
	// candidates are states that have not lasted long enough to be findings.
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +optional
	Candidates []EfficiencyCandidate `json:"candidates,omitempty"`
	// conditions holds Evaluated: whether the target could be judged, and if not, why.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:XValidation:rule="self.all(c, c.lastTransitionTime > timestamp(0))",message="lastTransitionTime must be an RFC 3339 time"
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=effr
// +kubebuilder:printcolumn:name="Target Kind",type=string,JSONPath=`.spec.targetRef.kind`
// +kubebuilder:printcolumn:name="Target Name",type=string,JSONPath=`.spec.targetRef.name`
// +kubebuilder:printcolumn:name="Top Finding",type=string,JSONPath=`.status.findings[0].type`
// +kubebuilder:printcolumn:name="Savings",type=string,JSONPath=`.status.monthlySavings`
// +kubebuilder:printcolumn:name="Evaluated",type=string,JSONPath=`.status.conditions[?(@.type=='Evaluated')].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// EfficiencyReport says how one object could be sized or run better, with the evidence, the
// estimated saving and a patch to review. The operator writes it; a member cluster writes copies of
// its own into its namespace on the hub. The platform applies a finding only where both the
// operator's efficiency.apply setting and the target's own annotation ask for it.
//
// The rules on durations, times and quantities admit only what Go can decode: one value it could not
// would fail the hub's typed list of every member's reports.
type EfficiencyReport struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec says what the report is about.
	// +required
	Spec EfficiencyReportSpec `json:"spec"`

	// status is the latest judgement.
	// +optional
	Status EfficiencyReportStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// EfficiencyReportList contains a list of EfficiencyReport
type EfficiencyReportList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []EfficiencyReport `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &EfficiencyReport{}, &EfficiencyReportList{})
		return nil
	})
}
