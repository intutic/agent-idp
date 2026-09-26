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

package controller

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/metering"
)

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=telemetrypolicies,verbs=get;list;watch

const (
	reasonPolicyApplied        = "PolicyApplied"
	reasonDefaultPolicyApplied = "DefaultPolicyApplied"
	reasonNoPolicy             = "NoPolicy"
	reasonPolicyNotFound       = "PolicyNotFound"
)

// TelemetrySettings is pkg/metering.TelemetrySettings — see that package's doc for why the
// wire type shared with cmd/usage-ingest lives there instead of here (avoids pulling this
// package's much heavier controller-runtime/K8s API dependency tree into that binary, which
// is deliberately K8s-API-free). Aliased here purely so this file's own signatures don't
// need "metering." on every line.
type TelemetrySettings = metering.TelemetrySettings

// builtInTelemetrySettings is pkg/metering.BuiltInTelemetrySettings — the operator's own
// hardcoded fallback, the third and last tier of TelemetrySpec.PolicyRef's resolution,
// applied when a ManagedAgent has neither an explicit policyRef nor a namespace default
// TelemetryPolicy. See that package's doc for the full rationale.
var builtInTelemetrySettings = metering.BuiltInTelemetrySettings

// TelemetryReconciler is the M16/D17 telemetry sub-reconciler, replacing the M2
// subreconcilers.TelemetryStub. It resolves THIS agent's own telemetry settings (three-tier:
// explicit spec.telemetry.policyRef, else the namespace's default TelemetryPolicy, else
// builtInTelemetrySettings) and reports the outcome as this facet's condition —
// PolicyApplied/DefaultPolicyApplied/NoPolicy are all True (absence of a policy isn't failure,
// matching GuardrailReady's own honesty convention); only a dangling policyRef is False.
//
// It writes nothing. The telemetry-policies ConfigMap usage-ingest mounts and the collector
// configuration are cluster-wide objects rendered from every agent at once by
// TelemetryRenderReconciler, which watches ManagedAgents and TelemetryPolicies itself; until
// 2026-09-25 this facet re-rendered both on every agent reconcile (see that controller's doc
// for the cost). resolve is shared with that controller and with AnalyticsReconciler.
//
// Like GuardrailReady, ConditionTelemetryReady stays excluded from Ready aggregation (see
// phase.go's subConditionTypes) — a metering hiccup must not block an otherwise-healthy
// agent from serving.
type TelemetryReconciler struct {
	Client client.Client
}

var _ subreconcilers.SubReconciler = (*TelemetryReconciler)(nil)

func (r *TelemetryReconciler) Name() string { return facetTelemetry }

func (r *TelemetryReconciler) ConditionType() string {
	return platformv1beta1.ConditionTelemetryReady
}

func (r *TelemetryReconciler) Reconcile(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	_, reason, message, err := r.resolve(ctx, ma)
	if err != nil {
		return subreconcilers.Outcome{}, err
	}
	if reason == reasonPolicyNotFound {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reason, Message: message}, nil
	}
	return subreconcilers.Reconciled(reason), nil
}

// resolve implements TelemetrySpec.PolicyRef's three-tier precedence for one agent. Only a
// genuine API error (never NotFound) becomes the returned error — every semantic outcome is
// encoded in reason/message, matching GuardrailReconciler.Reconcile's own convention.
//
// Found live (Aug 2026): a dangling policyRef must still return builtInTelemetrySettings,
// not a zero-valued TelemetrySettings{} — samplingPercent=0/retentionDays=0 would tell
// usage-ingest to drop every event and immediately expire every row for that agent, a real
// silent-data-loss risk from a simple typo'd ref. The condition still reports
// False/PolicyNotFound so the misconfiguration is visible; only the rendered ConfigMap
// entry fails open, matching this reconciler's own "a metering hiccup must not make things
// worse than no policy at all" doc.
func (r *TelemetryReconciler) resolve(ctx context.Context, ma *platformv1beta1.ManagedAgent) (settings TelemetrySettings, reason, message string, err error) {
	settings, _, reason, message, err = r.resolvePolicy(ctx, ma)
	return settings, reason, message, err
}

// resolvePolicy is resolve with the TelemetryPolicy the settings came from — nil for the
// built-in fallback (no policy, or a dangling ref). TelemetryRenderReconciler needs the
// policy itself for its billing section.
func (r *TelemetryReconciler) resolvePolicy(ctx context.Context, ma *platformv1beta1.ManagedAgent) (settings TelemetrySettings, policy *platformv1beta1.TelemetryPolicy, reason, message string, err error) {
	if ref := ma.Spec.Telemetry.PolicyRef; ref != "" {
		tp := &platformv1beta1.TelemetryPolicy{}
		getErr := r.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ref}, tp)
		switch {
		case apierrors.IsNotFound(getErr):
			return builtInTelemetrySettings, nil, reasonPolicyNotFound, "TelemetryPolicy " + ref + " not found", nil
		case getErr != nil:
			return TelemetrySettings{}, nil, "", "", getErr
		}
		return settingsFrom(tp), tp, reasonPolicyApplied, "", nil
	}

	var siblings platformv1beta1.TelemetryPolicyList
	if err := r.Client.List(ctx, &siblings, client.InNamespace(ma.Namespace)); err != nil {
		return TelemetrySettings{}, nil, "", "", err
	}
	for i := range siblings.Items {
		if siblings.Items[i].Spec.Default {
			return settingsFrom(&siblings.Items[i]), &siblings.Items[i], reasonDefaultPolicyApplied, "", nil
		}
	}
	return builtInTelemetrySettings, nil, reasonNoPolicy, "", nil
}

// settingsFrom projects a TelemetryPolicy's spec onto TelemetrySettings, starting from
// builtInTelemetrySettings so any field the CRD's own kubebuilder defaults haven't
// materialized yet (e.g. a policy applied before structural defaulting, or read via a
// fake client in a unit test) still resolves to a sane value instead of a zero one.
func settingsFrom(tp *platformv1beta1.TelemetryPolicy) TelemetrySettings {
	s := builtInTelemetrySettings
	if tp.Spec.SamplingPercent != nil {
		s.SamplingPercent = *tp.Spec.SamplingPercent
	}
	if tp.Spec.RetentionDays != nil {
		s.RetentionDays = *tp.Spec.RetentionDays
	}
	s.DecisionLogs = tp.Spec.DecisionLogs
	if tp.Spec.Export.Target != "" {
		s.ExportTarget = tp.Spec.Export.Target
	}
	s.ExportEndpoint = tp.Spec.Export.Endpoint
	if tp.Spec.Analytics.Enabled != nil {
		s.AnalyticsEnabled = *tp.Spec.Analytics.Enabled
	}
	if tp.Spec.Analytics.Sensitivity != "" {
		s.AnalyticsSensitivity = tp.Spec.Analytics.Sensitivity
	}
	if tp.Spec.Analytics.Model != "" {
		s.AnalyticsModel = tp.Spec.Analytics.Model
	}
	return s
}

// Teardown owns nothing per agent: telemetry-policies and the collector configuration are
// cluster-wide (owner=nil) and TelemetryRenderReconciler re-renders them without the departing
// agent as soon as its deletionTimestamp is set — a deleted agent's spans must stop leaving
// the cluster at once, even when no other agent is around to reconcile.
func (r *TelemetryReconciler) Teardown(context.Context, *platformv1beta1.ManagedAgent) error {
	return nil
}
