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

package metering

import "slices"

// TelemetrySettings is one ManagedAgent's resolved telemetry configuration — the wire type
// shared between internal/controller.TelemetryRenderReconciler (which renders one JSON-encoded
// value per agent, keyed by KeyAlias, into the telemetry-policies ConfigMap) and
// cmd/usage-ingest (which reads it back off that ConfigMap's mounted volume). Kept in this
// low-dependency package rather than duplicated or defined in internal/controller, since
// pkg/metering is already a dependency of both sides (internal/controller via
// AgentSessionReconciler's UsageStore; cmd/usage-ingest directly) without pulling
// internal/controller's much heavier controller-runtime/K8s API dependency tree into the
// usage-ingest binary, which is deliberately K8s-API-free (see cmd/usage-ingest's own doc).
type TelemetrySettings struct {
	SamplingPercent int32  `json:"samplingPercent"`
	RetentionDays   int32  `json:"retentionDays"`
	DecisionLogs    bool   `json:"decisionLogs"`
	ExportTarget    string `json:"exportTarget"`
	ExportEndpoint  string `json:"exportEndpoint,omitempty"`
	// AnalyticsEnabled/AnalyticsSensitivity/AnalyticsModel are M24's anomaly-detection settings.
	AnalyticsEnabled     bool   `json:"analyticsEnabled"`
	AnalyticsSensitivity string `json:"analyticsSensitivity"`
	AnalyticsModel       string `json:"analyticsModel,omitempty"`

	// Billing, when set, has usage-ingest export this agent's usage rows — see BillingSettings.
	Billing *BillingSettings `json:"billing,omitempty"`
}

// BillingSettings is one agent's resolved TelemetryPolicy.spec.billing: the exporter and
// endpoint as written, the subject the operator resolved from the agent's Tenant, and the
// key under which the operator projected the policy's credential into usage-ingest's
// billing-credentials mount. An agent whose tenant yields no subject gets no
// BillingSettings at all (its rows are kept unexported), which TelemetryPolicy's
// BillingReady condition reports.
type BillingSettings struct {
	Exporter      string   `json:"exporter"`
	Endpoint      string   `json:"endpoint"`
	Subject       string   `json:"subject"`
	CredentialKey string   `json:"credentialKey"`
	Meters        []string `json:"meters,omitempty"`
	// MemberReported says which clusters' member-reported rows are exported, by cluster operator
	// (Platform, ThirdParty). Nil exports Platform clusters' rows only.
	MemberReported map[string]bool `json:"memberReported,omitempty"`
}

// ExportsMember reports whether member-reported rows from a cluster run by operator are exported.
func (b *BillingSettings) ExportsMember(operator string) bool {
	if b == nil {
		return false
	}
	if b.MemberReported == nil {
		return operator == "Platform"
	}
	return b.MemberReported[operator]
}

// Exports reports whether meter is among the meters this agent's billing exports (empty
// Meters exports every billing-authoritative meter).
func (b *BillingSettings) Exports(meter Meter) bool {
	if b == nil {
		return false
	}
	if len(b.Meters) == 0 {
		return true
	}
	return slices.Contains(b.Meters, string(meter))
}

// BuiltInTelemetrySettings is the operator's own hardcoded fallback — the third and last
// tier of TelemetryReconciler's policyRef resolution (namespace default, then this),
// applied when a ManagedAgent resolves no TelemetryPolicy at all, and the value
// cmd/usage-ingest itself falls back to for any agent missing from telemetry-policies
// entirely (e.g. before the ConfigMap has synced, or a very new agent). Matches
// TelemetryPolicySpec's own struct-level kubebuilder defaults (100/30/UsageIngest) so a
// real TelemetryPolicy with every field left at its CRD default behaves identically to no
// policy at all.
var BuiltInTelemetrySettings = TelemetrySettings{
	SamplingPercent: 100, RetentionDays: 30, ExportTarget: "UsageIngest",
	AnalyticsEnabled: true, AnalyticsSensitivity: "medium", AnalyticsModel: "ewma",
}
