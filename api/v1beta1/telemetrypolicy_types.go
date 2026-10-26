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

// TelemetryExportSpec configures where this policy's sampled usage/decision-log data is
// sent. UsageIngest (the default) is this operator's own pkg/metering pipeline — no
// endpoint needed, it's a fixed in-cluster address the chart already wires up. OTLP sends
// to an arbitrary external collector instead, which needs an endpoint to be reachable at
// all.
//
// +kubebuilder:validation:XValidation:rule="self.target != 'OTLP' || has(self.endpoint)",message="endpoint is required when target is OTLP"
// +kubebuilder:validation:XValidation:rule="self.target != 'OTLP' || !has(self.endpoint) || self.endpoint.startsWith('http://') || self.endpoint.startsWith('https://')",message="endpoint must be an http:// or https:// OTLP/HTTP base URL"
type TelemetryExportSpec struct {
	// target selects the export destination.
	// +kubebuilder:validation:Enum=UsageIngest;OTLP
	// +kubebuilder:default=UsageIngest
	// +optional
	Target string `json:"target,omitempty"`

	// endpoint is the external OTLP/HTTP collector base URL (http:// or https://; the
	// collector's otlphttp exporter appends /v1/traces). Required when target is OTLP;
	// meaningless (and ignored) for UsageIngest. With OTLP the platform's own OpenTelemetry
	// Collector forwards this policy's agents' spans there, sampled at samplingPercent, while
	// the metering copy still flows to usage-ingest in full.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
}

// TelemetryBillingSpec exports every billing-authoritative usage row of this policy's agents
// (tokens_in, tokens_out, usd_cost from LiteLLM; sandbox_seconds from the operator; a2a_calls from the gateway; vendor_requests, vendor_bytes from a vendor-hosted model's egress gateway) to a
// billing system, once each. usage-ingest keeps an outbox column on usage_events and posts
// unexported rows in batches; a row is marked exported only after the billing system
// accepted it, so a restart re-posts at most a batch, under the same idempotency keys.
//
// +kubebuilder:validation:XValidation:rule="self.endpoint.startsWith('http://') || self.endpoint.startsWith('https://')",message="endpoint must be an http:// or https:// base URL"
type TelemetryBillingSpec struct {
	// exporter selects the wire format: openmeter (CloudEvents batch to POST
	// /api/v1/events) or lago (POST /api/v1/events/batch, at most 100 per call).
	// +kubebuilder:validation:Enum=openmeter;lago
	Exporter string `json:"exporter"`

	// endpoint is the billing system's base URL; the exporter appends its own paths.
	Endpoint string `json:"endpoint"`

	// credentialSecretRef names a Secret in this policy's namespace whose "token" key is the
	// bearer token the exporter authenticates with. The operator projects it into
	// usage-ingest; usage-ingest itself never reads the Kubernetes API.
	CredentialSecretRef string `json:"credentialSecretRef"`

	// subjectFrom is what the billing system's subject (OpenMeter subject, Lago
	// external_subscription_id) is taken from: the agent's Tenant's spec.billingAccountRef
	// (the default; an agent whose tenant has none is reported by BillingReady and its rows
	// stay unexported) or the Tenant's own name.
	// +kubebuilder:validation:Enum=tenantBillingAccountRef;tenantName
	// +kubebuilder:default=tenantBillingAccountRef
	// +optional
	SubjectFrom string `json:"subjectFrom,omitempty"`

	// meters restricts what is exported; empty exports every billing-authoritative meter.
	// +kubebuilder:validation:items:Enum=tokens_in;tokens_out;usd_cost;sandbox_seconds;a2a_calls;vendor_requests;vendor_bytes
	// +optional
	Meters []string `json:"meters,omitempty"`

	// memberReported says which member clusters' own word about a placed agent's usage is
	// exported, by who runs the cluster (FleetCluster spec.operator). A member reports the usage
	// it metered; the hub cannot check it. Default: clusters the platform runs, not third-party
	// ones. Configure billing on the hub or on the member, not both, or the usage bills twice.
	// +optional
	MemberReported *MemberReportedBilling `json:"memberReported,omitempty"`
}

// MemberReportedBilling picks, per cluster operator, whether member-reported usage is exported.
type MemberReportedBilling struct {
	// platform is for clusters the platform team runs.
	// +kubebuilder:validation:Enum=Include;Exclude
	// +kubebuilder:default=Include
	// +optional
	Platform string `json:"platform,omitempty"`
	// thirdParty is for clusters someone else runs.
	// +kubebuilder:validation:Enum=Include;Exclude
	// +kubebuilder:default=Exclude
	// +optional
	ThirdParty string `json:"thirdParty,omitempty"`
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

	// model picks the baseline a minute is judged against. "ewma" (the default) is an
	// exponentially weighted mean of the agent's preceding hour — blind to the time of day, so
	// the first busy minute of every morning reads as a burst. "seasonal" is an additive
	// Holt-Winters fit (level plus a 24-hour seasonal component) of the agent's hourly means
	// over the preceding seven days, comparing an agent with itself at the same hour (UTC); it
	// judges by ewma, and says so in the Event, until seven days of history exist. Both are
	// deterministic and every flag carries the value, baseline, standard deviation and z-score
	// that produced it (agent_anomalies.model records which model judged).
	// "iforest" (an isolation forest) and "autoencoder" (a small dense autoencoder) judge each
	// minute as one vector — calls, tokens in and out per call, cost per call, guardrail blocks
	// — against a model fitted to the agent's active minutes of the preceding seven days, so
	// they catch a change of shape no single series shows (replies five times longer at the
	// usual call rate). Each flag carries the score, its threshold and every feature's share
	// of the score (agent_anomalies.attribution); both judge by ewma, and say so, until 240
	// active minutes of history exist. The autoencoder also sees a first-ever value of a
	// feature that never varied (a first guardrail block); the forest cannot split on it.
	// +kubebuilder:validation:Enum=ewma;seasonal;iforest;autoencoder
	// +kubebuilder:default=ewma
	// +optional
	Model string `json:"model,omitempty"`
}

// TelemetryPolicySpec defines the desired state of TelemetryPolicy — D17's enforcement
// point for sampling, retention, and decision-log capture. Retention is applied at
// first-party ingest (cmd/usage-ingest); sampling is applied at the platform's OpenTelemetry
// Collector to the EXPORT copy of an agent's spans only (export.target=OTLP), because the
// ingest copy feeds usage_events, the billing-authoritative table, which is never sampled.
// The collector config is rendered by the operator (pkg/metering/otelconfig): one routing
// row per exporting agent and one pipeline per distinct (endpoint, samplingPercent) — not the
// per-tenant pipelines D17 rejected as fragile.
type TelemetryPolicySpec struct {
	// samplingPercent is the fraction of this policy's agents' spans forwarded to
	// export.endpoint when export.target is OTLP, 0-100. 100 (the default) exports everything;
	// 0 exports nothing. It never affects metering: every span still reaches usage-ingest, so
	// with the default export target the field has no effect (the webhook warns).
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

	// decisionLogs, when true, keeps every guardrail decision made for this policy's agents —
	// each verdict that redacted, blocked or held traffic, from the gateway hook (inbound turns
	// and replies through the platform's A2A gateway) and from the agents' guardians (their own
	// model calls) — in the usage store's decision_logs table, under the same retentionDays as
	// their usage rows. Off, the enforcement points still act; nothing is recorded.
	// +optional
	DecisionLogs bool `json:"decisionLogs,omitempty"`

	// analytics configures behavioral anomaly detection (M24) for agents governed by this
	// policy.
	// +optional
	Analytics TelemetryAnalyticsSpec `json:"analytics,omitempty"`

	// billing exports this policy's agents' usage to a billing system — see
	// TelemetryBillingSpec. Unset keeps usage in usage-postgres only.
	// +optional
	Billing *TelemetryBillingSpec `json:"billing,omitempty"`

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
