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
	"log/slog"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/metering/otelconfig"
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

	// Collector, when set, makes this reconciler also render the OpenTelemetry Collector's
	// configuration (pkg/metering/otelconfig) into Collector.ConfigMapName next to
	// telemetry-policies, and pin its hash on the collector Deployment's pod template so the
	// collector restarts when an agent's export route or samplingPercent changes. Nil (envtest,
	// metering disabled) renders the telemetry-policies ConfigMap only.
	Collector *CollectorOptions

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
	return platformv1beta1.ConditionTelemetryReady
}

func (r *TelemetryReconciler) Reconcile(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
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
func (r *TelemetryReconciler) resolve(ctx context.Context, ma *platformv1beta1.ManagedAgent) (settings TelemetrySettings, reason, message string, err error) {
	if ref := ma.Spec.Telemetry.PolicyRef; ref != "" {
		tp := &platformv1beta1.TelemetryPolicy{}
		getErr := r.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: ref}, tp)
		switch {
		case apierrors.IsNotFound(getErr):
			return builtInTelemetrySettings, reasonPolicyNotFound, "TelemetryPolicy " + ref + " not found", nil
		case getErr != nil:
			return TelemetrySettings{}, "", "", getErr
		}
		return settingsFrom(tp), reasonPolicyApplied, "", nil
	}

	var siblings platformv1beta1.TelemetryPolicyList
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
	return s
}

// render recomputes telemetry-policies' entire data map from every ManagedAgent in the
// cluster and SSA-applies it as one full object — see this type's doc for why a full
// recompute, not an incremental per-agent key-patch.
func (r *TelemetryReconciler) render(ctx context.Context) error {
	metricTelemetryRenders.Inc()
	var agents platformv1beta1.ManagedAgentList
	if err := r.Client.List(ctx, &agents); err != nil {
		return fmt.Errorf("listing ManagedAgents: %w", err)
	}

	data := make(map[string]string, len(agents.Items))
	var routes []otelconfig.Route
	for i := range agents.Items {
		agent := &agents.Items[i]
		if agent.DeletionTimestamp != nil {
			// Teardown renders for the agents that remain; the one on its way out must not
			// keep its export route (or its telemetry-policies entry) alive.
			continue
		}
		settings, _, _, err := r.resolve(ctx, agent)
		if err != nil {
			return fmt.Errorf("resolving telemetry settings for %s/%s: %w", agent.Namespace, agent.Name, err)
		}
		encoded, err := json.Marshal(settings)
		if err != nil {
			return fmt.Errorf("encoding telemetry settings for %s/%s: %w", agent.Namespace, agent.Name, err)
		}
		alias := litellm.KeyAlias(agent.Namespace, agent.Name)
		data[alias] = string(encoded)
		if settings.ExportTarget == exportTargetOTLP {
			// CEL already holds the endpoint to an http(s) URL; a value that still fails here
			// (pre-CEL object) must not take every other agent's export down with it.
			if err := otelconfig.ValidateEndpoint(settings.ExportEndpoint); err != nil {
				slog.Warn("TelemetryPolicy export endpoint skipped", "agent", agent.Namespace+"/"+agent.Name, "err", err)
				continue
			}
			routes = append(routes, otelconfig.Route{Agent: alias, Endpoint: settings.ExportEndpoint, SamplingPercent: settings.SamplingPercent})
		}
	}

	cm := &corev1.ConfigMap{
		// TypeMeta must be set explicitly for the same reason SandboxReconciler's guardian
		// ConfigMap sets it — see that type's identical comment.
		TypeMeta:   metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: telemetryConfigMapName, Namespace: r.configMapNamespace()},
		Data:       data,
	}
	if err := r.Applier.Apply(ctx, cm, nil); err != nil {
		return err
	}
	return r.renderCollector(ctx, routes)
}

// exportTargetOTLP is TelemetryExportSpec.Target's value for an external collector.
const exportTargetOTLP = "OTLP"

// CollectorOptions locates the OpenTelemetry Collector this operator configures — see
// TelemetryReconciler.Collector.
type CollectorOptions struct {
	// ConfigMapName is the ConfigMap the collector Deployment mounts (key config.yaml); it
	// lives in the same namespace as telemetry-policies.
	ConfigMapName string
	// DeploymentName is the collector Deployment whose pod template carries the config hash.
	DeploymentName string
	// UsageIngestEndpoint is cmd/usage-ingest's otlphttp base URL, the never-sampled pipeline.
	UsageIngestEndpoint string
	// QueueDir is the collector's file_storage directory (the chart mounts the queue volume there).
	QueueDir string
}

const (
	// collectorConfigKey is the file name inside the collector ConfigMap.
	collectorConfigKey = "config.yaml"
	// collectorHashAnnotation on the collector's pod template ties a running collector to the
	// rendered configuration; changing it is what restarts the collector.
	collectorHashAnnotation = "agentidp.io/otel-config-hash"
	// collectorFieldManager owns exactly that annotation on the Helm-owned Deployment. Its own
	// manager, because a partial apply under the shared manager would claim the whole object
	// and strip what it omits (see ssa.go's doc and the ToolBinding precedent).
	collectorFieldManager = "agent-idp-operator-otel"
)

// renderCollector writes the collector configuration for routes and pins its hash on the
// collector Deployment. A missing Deployment (metering disabled, chart not yet upgraded) is
// not an error: the ConfigMap is still rendered so the collector picks it up when it appears.
func (r *TelemetryReconciler) renderCollector(ctx context.Context, routes []otelconfig.Route) error {
	if r.Collector == nil {
		return nil
	}
	rendered, err := otelconfig.Render(otelconfig.Static{
		UsageIngestEndpoint: r.Collector.UsageIngestEndpoint, QueueDir: r.Collector.QueueDir,
	}, routes)
	if err != nil {
		return fmt.Errorf("rendering collector config: %w", err)
	}
	cm := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: r.Collector.ConfigMapName, Namespace: r.configMapNamespace()},
		Data:       map[string]string{collectorConfigKey: string(rendered)},
	}
	if err := r.Applier.Apply(ctx, cm, nil); err != nil {
		return fmt.Errorf("applying %s: %w", r.Collector.ConfigMapName, err)
	}

	patch := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": r.Collector.DeploymentName, "namespace": r.configMapNamespace()},
		"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
			"annotations": map[string]any{collectorHashAnnotation: otelconfig.Hash(rendered)},
		}}},
	}}
	err = r.Client.Patch(ctx, patch, client.Apply, //nolint:staticcheck // unstructured has no ApplyConfiguration; see Applier.Apply
		client.FieldOwner(collectorFieldManager), client.ForceOwnership)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("pinning %s on Deployment %s: %w", collectorHashAnnotation, r.Collector.DeploymentName, err)
	}
	return nil
}

// Teardown owns nothing per agent (telemetry-policies and the collector config are cluster-wide,
// owner=nil), but it does re-render both without the departing agent: until 2026-09-24 that was
// left to "the next surviving agent's reconcile", which is fine for a usage-ingest lookup key
// but not for an export route — a deleted agent's spans must stop leaving the cluster at once,
// and with no other agent around nothing else would ever re-render. render skips agents that
// carry a deletionTimestamp, which this one does by the time Teardown runs.
func (r *TelemetryReconciler) Teardown(ctx context.Context, _ *platformv1beta1.ManagedAgent) error {
	return r.render(ctx)
}

// RenderAll renders both ConfigMaps from every ManagedAgent in the cluster, outside any one
// agent's reconcile. cmd/main.go runs it once at startup so the collector has a configuration
// to mount before (or without) any agent existing — the collector Deployment's mount is not
// optional, and a cluster with metering but no agents yet is the normal first state.
func (r *TelemetryReconciler) RenderAll(ctx context.Context) error {
	return r.render(ctx)
}
