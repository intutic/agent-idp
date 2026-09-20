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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// TelemetryExportSpec configures where this policy's sampled usage/decision-log data is
// sent. UsageIngest (the default) is this operator's own pkg/metering pipeline — no
// endpoint needed, it's a fixed in-cluster address the chart already wires up. OTLP sends
// to an arbitrary external collector instead, which needs an endpoint to be reachable at
// all.
//
// +kubebuilder:validation:XValidation:rule="self.target != 'OTLP' || has(self.endpoint)",message="endpoint is required when target is OTLP"
type TelemetryExportSpec struct {
	// target selects the export destination.
	// +kubebuilder:validation:Enum=UsageIngest;OTLP
	// +kubebuilder:default=UsageIngest
	// +optional
	Target string `json:"target,omitempty"`

	// endpoint is the external OTLP collector address. Required when target is OTLP;
	// meaningless (and ignored) for UsageIngest.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
}

// TelemetryAnalyticsSpec configures M24 behavioral anomaly detection. Detection only informs
// (AnomalyDetected Events, AgentCard risk); it never blocks an agent.
type TelemetryAnalyticsSpec struct {
	// enabled turns anomaly detection on. A pointer so an explicit false survives typed-client
	// round trips (an omitempty bool with a true default would silently re-enable).
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// sensitivity trades false positives for recall: high flags smaller deviations from an
	// agent's baseline, low only gross ones.
	// +kubebuilder:validation:Enum=low;medium;high
	// +kubebuilder:default=medium
	// +optional
	Sensitivity string `json:"sensitivity,omitempty"`
}

// TelemetryPolicySpec defines the desired state of TelemetryPolicy — D17's enforcement
// point for sampling, retention, and decision-log capture, applied at first-party ingest
// (pkg/metering/cmd/usage-ingest) rather than the OTel collector, which stays static
// batch-only (see the implementation plan's D17 rationale: per-tenant collector pipelines
// on a shared singleton were rejected as fragile).
type TelemetryPolicySpec struct {
	// samplingPercent is the fraction of usage events sampled for export, 0-100. 100 (the
	// default) exports everything — sampling is an opt-in cost/volume control, not a
	// default-on behavior.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=100
	// +optional
	SamplingPercent *int32 `json:"samplingPercent,omitempty"`

	// retentionDays bounds how long this policy's usage_events rows are kept before a
	// periodic store sweep deletes them.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=30
	// +optional
	RetentionDays *int32 `json:"retentionDays,omitempty"`

	// export configures where sampled telemetry is sent.
	// +optional
	Export TelemetryExportSpec `json:"export,omitempty"`

	// decisionLogs, when true, additionally captures guardrail verdict decision logs (the
	// pkg/guardrails.Verdict audit trail) for agents governed by this policy.
	// +optional
	DecisionLogs bool `json:"decisionLogs,omitempty"`

	// analytics configures behavioral anomaly detection (M24) for agents governed by this
	// policy.
	// +optional
	Analytics TelemetryAnalyticsSpec `json:"analytics,omitempty"`

	// default marks this policy as the namespace's implicit policy for any ManagedAgent
	// that doesn't set spec.telemetry.policyRef explicitly (explicit ref beats namespace
	// default beats the operator's own hardcoded fallback — see TelemetryReconciler's doc).
	// At most one TelemetryPolicy per namespace may set this true: a validating webhook
	// enforces it, not CEL, since the rule spans sibling objects, not just this one's own
	// fields (cross-object uniqueness isn't CEL-expressible against a single resource).
	// +optional
	Default bool `json:"default,omitempty"`
}

// TelemetryPolicyStatus defines the observed state of TelemetryPolicy.
type TelemetryPolicyStatus struct {
	// conditions represent the current state of the TelemetryPolicy resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Default",type=boolean,JSONPath=`.spec.default`
// +kubebuilder:printcolumn:name="Sampling",type=integer,JSONPath=`.spec.samplingPercent`

// TelemetryPolicy is the Schema for the telemetrypolicies API
type TelemetryPolicy struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of TelemetryPolicy
	// +required
	Spec TelemetryPolicySpec `json:"spec"`

	// status defines the observed state of TelemetryPolicy
	// +optional
	Status TelemetryPolicyStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// TelemetryPolicyList contains a list of TelemetryPolicy
type TelemetryPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []TelemetryPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &TelemetryPolicy{}, &TelemetryPolicyList{})
		return nil
	})
}
