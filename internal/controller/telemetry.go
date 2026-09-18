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
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/internal/controller/subreconcilers"
	"github.com/ishangupta-ds/agent-idp/pkg/litellm"
	"github.com/ishangupta-ds/agent-idp/pkg/metering"
)

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=telemetrypolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch

// telemetryConfigMapName is the ConfigMap cmd/usage-ingest mounts and hot-reloads (M16.3) —
// see TelemetryReconciler's doc for what renders it.
const telemetryConfigMapName = "telemetry-policies"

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

// TelemetryReconciler is the M16/D17 real telemetry sub-reconciler, replacing the M2
// subreconcilers.TelemetryStub. Two things happen on every pass, for every ManagedAgent's
// own reconcile:
//
//  1. Resolve THIS agent's own telemetry settings (three-tier: explicit
//     spec.telemetry.policyRef, else the namespace's default TelemetryPolicy, else
//     builtInTelemetrySettings) and report it as this facet's condition — PolicyApplied/
//     DefaultPolicyApplied/NoPolicy are all True (absence of a policy isn't failure, matching
//     GuardrailReady's own honesty convention); only a dangling policyRef is False.
//  2. Re-render the WHOLE telemetry-policies ConfigMap from EVERY ManagedAgent in the
//     cluster (not just this one) — usage-ingest needs the full per-agent map to enforce
//     sampling/retention on any span, regardless of which agent's reconcile last ran.
//     Deliberately a full recompute + full-object SSA Apply (see Applier's own doc) under
//     owner=nil (no single ManagedAgent may own a cluster-wide ConfigMap) rather than a
//     per-agent incremental key-patch: this codebase has no existing precedent for N
//     reconcilers each owning one key of a shared object, and Applier's SetControllerReference
//     call would outright fail on the second agent's Apply if owner were non-nil (two
//     controllers can't both own one object). A full recompute is wasteful at real cluster
//     scale (every agent's reconcile re-lists every agent) but correct and simple — matching
//     this project's established "MVP simplification, revisit if scale demands it" precedent
//     (see pkg/metering/store.go's own no-partitioning doc for the identical tradeoff).
//
// Like GuardrailReady, ConditionTelemetryReady stays excluded from Ready aggregation (see
// phase.go's subConditionTypes) — a metering hiccup must not block an otherwise-healthy
// agent from serving.
type TelemetryReconciler struct {
	Client  client.Client
	Applier *Applier

	// ConfigMapNamespace is where telemetry-policies is rendered — defaults to
	// defaultSystemNamespace (this operator's own install namespace, matching
	// SandboxReconciler.SystemNamespace's identical fallback convention) when empty.
	ConfigMapNamespace string
}

func (r *TelemetryReconciler) configMapNamespace() string {
	if r.ConfigMapNamespace != "" {
		return r.ConfigMapNamespace
	}
	return defaultSystemNamespace
}

var _ subreconcilers.SubReconciler = (*TelemetryReconciler)(nil)

func (r *TelemetryReconciler) Name() string { return facetTelemetry }

func (r *TelemetryReconciler) ConditionType() string {
	return platformv1alpha1.ConditionTelemetryReady
}

func (r *TelemetryReconciler) Reconcile(ctx context.Context, ma *platformv1alpha1.ManagedAgent) (subreconcilers.Outcome, error) {
	_, reason, message, err := r.resolve(ctx, ma)
	if err != nil {
		return subreconcilers.Outcome{}, err
	}

	if err := r.render(ctx); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("rendering %s ConfigMap: %w", telemetryConfigMapName, err)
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
func (r *TelemetryReconciler) resolve(ctx context.Context, ma *platformv1alpha1.ManagedAgent) (settings TelemetrySettings, reason, message string, err error) {
	if ref := ma.Spec.Telemetry.PolicyRef; ref != "" {
		tp := &platformv1alpha1.TelemetryPolicy{}
		getErr := r.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ref}, tp)
		switch {
		case apierrors.IsNotFound(getErr):
			return builtInTelemetrySettings, reasonPolicyNotFound, "TelemetryPolicy " + ref + " not found", nil
		case getErr != nil:
			return TelemetrySettings{}, "", "", getErr
		}
		return settingsFrom(tp), reasonPolicyApplied, "", nil
	}

	var siblings platformv1alpha1.TelemetryPolicyList
	if err := r.Client.List(ctx, &siblings, client.InNamespace(ma.Namespace)); err != nil {
		return TelemetrySettings{}, "", "", err
	}
	for i := range siblings.Items {
		if siblings.Items[i].Spec.Default {
			return settingsFrom(&siblings.Items[i]), reasonDefaultPolicyApplied, "", nil
		}
	}
	return builtInTelemetrySettings, reasonNoPolicy, "", nil
}

// settingsFrom projects a TelemetryPolicy's spec onto TelemetrySettings, starting from
// builtInTelemetrySettings so any field the CRD's own kubebuilder defaults haven't
// materialized yet (e.g. a policy applied before structural defaulting, or read via a
// fake client in a unit test) still resolves to a sane value instead of a zero one.
func settingsFrom(tp *platformv1alpha1.TelemetryPolicy) TelemetrySettings {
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
	return s
}

// render recomputes telemetry-policies' entire data map from every ManagedAgent in the
// cluster and SSA-applies it as one full object — see this type's doc for why a full
// recompute, not an incremental per-agent key-patch.
func (r *TelemetryReconciler) render(ctx context.Context) error {
	var agents platformv1alpha1.ManagedAgentList
	if err := r.Client.List(ctx, &agents); err != nil {
		return fmt.Errorf("listing ManagedAgents: %w", err)
	}

	data := make(map[string]string, len(agents.Items))
	for i := range agents.Items {
		agent := &agents.Items[i]
		settings, _, _, err := r.resolve(ctx, agent)
		if err != nil {
			return fmt.Errorf("resolving telemetry settings for %s/%s: %w", agent.Namespace, agent.Name, err)
		}
		encoded, err := json.Marshal(settings)
		if err != nil {
			return fmt.Errorf("encoding telemetry settings for %s/%s: %w", agent.Namespace, agent.Name, err)
		}
		data[litellm.KeyAlias(agent.Namespace, agent.Name)] = string(encoded)
	}

	cm := &corev1.ConfigMap{
		// TypeMeta must be set explicitly for the same reason SandboxReconciler's guardian
		// ConfigMap sets it — see that type's identical comment.
		TypeMeta:   metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: telemetryConfigMapName, Namespace: r.configMapNamespace()},
		Data:       data,
	}
	return r.Applier.Apply(ctx, cm, nil)
}

func (r *TelemetryReconciler) Teardown(_ context.Context, _ *platformv1alpha1.ManagedAgent) error {
	// Nothing owned per-agent: telemetry-policies is a cluster-wide ConfigMap (owner=nil,
	// see render's doc) that outlives any single ManagedAgent — the next surviving agent's
	// reconcile re-renders it without this one's entry. Garbage-collecting the whole
	// ConfigMap when the LAST ManagedAgent is deleted is not implemented (a genuine, minor
	// gap: it would need a cluster-wide "any ManagedAgents left?" check here) — an empty or
	// stale-only ConfigMap left behind is harmless to usage-ingest, which just finds no
	// matching key for future spans.
	return nil
}
