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
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/analytics"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
)

// EventReasonAnomalyDetected is the Event reason AnalyticsReconciler emits (M24).
const EventReasonAnomalyDetected = "AnomalyDetected"

const (
	// analyticsBucket is the detector's time resolution.
	analyticsBucket = time.Minute
	// analyticsHistory is how many buckets form an agent's baseline.
	analyticsHistory = 60
	// analyticsLookback is how many recent complete buckets each pass judges. Two, not one:
	// usage_events arrive through the OTel collector's batching, so a minute judged right
	// after it ends may be missing its last rows. The second look at each minute, a pass
	// later, sees it complete; the anomaly store's per-bucket key keeps it from alerting twice.
	analyticsLookback = 2
	// analyticsInterval is the detection cadence.
	analyticsInterval = time.Minute
)

// AnalyticsStore is the subset of *metering.Store the detector needs.
type AnalyticsStore interface {
	Buckets(ctx context.Context, agent string, from, to time.Time, width time.Duration) ([]metering.Bucket, error)
	RecordAnomaly(ctx context.Context, a metering.Anomaly) (bool, error)
}

// AnalyticsReconciler is M24's behavioral anomaly detector: once a minute, for every
// ManagedAgent whose TelemetryPolicy enables analytics, it compares the agent's latest complete
// minutes of LLM activity (calls, tokens, cost) with the policy's model of its baseline — an
// EWMA of the preceding hour, or a seasonal fit of the preceding week (pkg/analytics) — records
// each anomaly once with the model that judged, and emits a Warning AnomalyDetected Event on the
// agent. AgentCardReconciler folds recent anomalies into the agent's risk score.
//
// Detection informs; it never blocks. Enforcement stays with guardrails and human approval.
type AnalyticsReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Store    AnalyticsStore
	Recorder record.EventRecorder
	Now      func() time.Time
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=managedagents,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=telemetrypolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile judges one agent's recent activity.
func (r *AnalyticsReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ma := &platformv1beta1.ManagedAgent{}
	if err := r.Get(ctx, req.NamespacedName, ma); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// A placed agent runs (and spends) on its fleet clusters; their own operators judge it.
	if !ma.DeletionTimestamp.IsZero() || ma.Spec.Placement != nil {
		return ctrl.Result{}, nil
	}

	settings, _, _, err := (&TelemetryReconciler{Client: r.Client}).resolve(ctx, ma)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("resolving telemetry policy: %w", err)
	}
	if !settings.AnalyticsEnabled {
		return ctrl.Result{RequeueAfter: analyticsInterval}, nil
	}

	anomalies, err := r.detect(ctx, litellm.KeyAlias(ma.Namespace, ma.Name), analytics.New(settings.AnalyticsModel),
		analytics.ConfigFor(settings.AnalyticsSensitivity))
	if err != nil {
		return ctrl.Result{}, err
	}
	for _, a := range anomalies {
		isNew, err := r.Store.RecordAnomaly(ctx, a.Anomaly)
		if err != nil {
			return ctrl.Result{}, err
		}
		if isNew {
			judged := a.Model
			if a.Reason != "" {
				judged += " (" + a.Reason + ")"
			}
			r.Recorder.Eventf(ma, corev1.EventTypeWarning, EventReasonAnomalyDetected,
				"%s: %s in the minute from %s, against a baseline of %s (z=%.1f, sensitivity %s, model %s)",
				a.Metric, formatMetric(a.Metric, a.Value), a.BucketStart.UTC().Format("15:04Z"),
				formatMetric(a.Metric, a.Baseline), a.Z, settings.AnalyticsSensitivity, judged)
		}
	}
	return ctrl.Result{RequeueAfter: analyticsInterval}, nil
}

// detectedAnomaly is an Anomaly with the verdict's explanation for the Event.
type detectedAnomaly struct {
	metering.Anomaly
	Reason string
}

// detect judges the last analyticsLookback complete buckets for agent with detector, each
// against the analyticsHistory buckets before it (and, for the seasonal model, the preceding
// analytics.SeasonDays of hourly means), and returns the anomalous ones.
func (r *AnalyticsReconciler) detect(ctx context.Context, agent string, detector analytics.Detector, cfg analytics.Config) ([]detectedAnomaly, error) {
	end := r.now().Truncate(analyticsBucket) // start of the current, incomplete bucket
	from := end.Add(-time.Duration(analyticsHistory+analyticsLookback) * analyticsBucket)
	buckets, err := r.Store.Buckets(ctx, agent, from, end, analyticsBucket)
	if err != nil {
		return nil, err
	}
	hourly := map[string][]float64{}
	if detector.Name() == analytics.ModelSeasonal {
		hourEnd := end.Truncate(time.Hour) // the current hour is incomplete
		hourFrom := hourEnd.Add(-analytics.SeasonDays * analytics.SeasonPeriod * time.Hour)
		hours, err := r.Store.Buckets(ctx, agent, hourFrom, hourEnd, time.Hour)
		if err != nil {
			return nil, err
		}
		nh := analytics.SeasonDays * analytics.SeasonPeriod
		for _, m := range analytics.Metrics {
			hourly[m.Name] = make([]float64, nh)
		}
		perMinute := float64(time.Hour / analyticsBucket)
		for _, b := range hours {
			i := int(b.Start.Sub(hourFrom) / time.Hour)
			if i < 0 || i >= nh {
				continue
			}
			hourly[analytics.MetricCalls.Name][i] = float64(b.Calls) / perMinute
			hourly[analytics.MetricTokens.Name][i] = b.Tokens / perMinute
			hourly[analytics.MetricUSD.Name][i] = b.USD / perMinute
		}
	}

	// Dense per-metric series, idle buckets as zeros, oldest first.
	n := analyticsHistory + analyticsLookback
	series := map[string][]float64{}
	for _, m := range analytics.Metrics {
		series[m.Name] = make([]float64, n)
	}
	for _, b := range buckets {
		i := int(b.Start.Sub(from) / analyticsBucket)
		if i < 0 || i >= n {
			continue
		}
		series[analytics.MetricCalls.Name][i] = float64(b.Calls)
		series[analytics.MetricTokens.Name][i] = b.Tokens
		series[analytics.MetricUSD.Name][i] = b.USD
	}

	var out []detectedAnomaly
	for i := analyticsHistory; i < n; i++ {
		start := from.Add(time.Duration(i) * analyticsBucket)
		for _, m := range analytics.Metrics {
			s := series[m.Name]
			res := detector.Detect(m, analytics.Series{History: s[i-analyticsHistory : i], Hourly: hourly[m.Name], HourOfDay: start.UTC().Hour()}, s[i], cfg)
			if !res.Anomalous {
				continue
			}
			out = append(out, detectedAnomaly{Anomaly: metering.Anomaly{
				Agent: agent, Metric: m.Name, BucketStart: start,
				Value: res.Value, Baseline: res.Baseline, Std: res.Std, Z: res.Z, Model: res.Model,
			}, Reason: res.Reason})
		}
	}
	return out, nil
}

func formatMetric(metric string, v float64) string {
	switch metric {
	case analytics.MetricUSD.Name:
		return fmt.Sprintf("$%.4f", v)
	case analytics.MetricCalls.Name:
		return fmt.Sprintf("%.1f calls", v)
	default:
		return fmt.Sprintf("%.0f %s", v, metric)
	}
}

func (r *AnalyticsReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// SetupWithManager registers the detector as its own ManagedAgent controller, separate from
// ManagedAgentReconciler so a slow metering query never delays an agent's provisioning.
func (r *AnalyticsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.ManagedAgent{}).
		Named("analytics").
		Complete(r)
}
