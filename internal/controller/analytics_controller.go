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
	"hash/fnv"
	"slices"
	"sync"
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
	BlockBuckets(ctx context.Context, agent string, from, to time.Time, width time.Duration) ([]metering.BlockBucket, error)
	RecordAnomaly(ctx context.Context, a metering.Anomaly) (bool, error)
}

// AnalyticsReconciler is M24's behavioral anomaly detector: once a minute, for every
// ManagedAgent whose TelemetryPolicy enables analytics, it compares the agent's latest complete
// minutes of LLM activity (calls, tokens, cost, and guardrail blocks) with the policy's model of
// its normal — an EWMA of the preceding hour, a seasonal fit of the preceding week, or an
// isolation forest or autoencoder fitted to the week's minutes (pkg/analytics) — records each
// anomaly once with the model that judged, and emits a Warning AnomalyDetected Event on the
// agent. AgentCardReconciler folds recent anomalies into the agent's risk score.
//
// Detection informs; it never blocks. Enforcement stays with guardrails and human approval.
type AnalyticsReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Store    AnalyticsStore
	Recorder record.EventRecorder
	Now      func() time.Time

	// training caches each agent's week of active minutes for the hour, so a multivariate
	// model is refitted each pass (milliseconds, and seeded, so the same rows give the same
	// model) without a week-long query each minute or a fitted forest per agent held in memory.
	mu       sync.Mutex
	training map[string]trainingWeek
}

type trainingWeek struct {
	hour time.Time
	rows [][]float64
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

	agent, cfg := litellm.KeyAlias(ma.Namespace, ma.Name), analytics.ConfigFor(settings.AnalyticsSensitivity)
	var anomalies []detectedAnomaly
	if analytics.IsVector(settings.AnalyticsModel) {
		anomalies, err = r.detectVector(ctx, agent, settings.AnalyticsModel, cfg)
	} else {
		anomalies, err = r.detect(ctx, agent, analytics.New(settings.AnalyticsModel), cfg)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	for _, a := range anomalies {
		isNew, err := r.Store.RecordAnomaly(ctx, a.Anomaly)
		if err != nil {
			return ctrl.Result{}, err
		}
		if isNew && a.Attribution != nil {
			r.Recorder.Eventf(ma, corev1.EventTypeWarning, EventReasonAnomalyDetected,
				"the minute from %s is unlike the agent's last week: score %.3f against a threshold of %.3f (sensitivity %s, model %s); %s; %s was %s against a median of %s",
				a.BucketStart.UTC().Format("15:04Z"), a.Z, a.Threshold, settings.AnalyticsSensitivity, a.Model,
				analytics.Explain(a.Attribution), a.Metric, formatMetric(a.Metric, a.Value), formatMetric(a.Metric, a.Baseline))
		} else if isNew {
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
	// Threshold is a multivariate verdict's score threshold.
	Threshold float64
}

// detectVector judges the last analyticsLookback complete minutes for agent with a
// multivariate model fitted to the preceding week's active minutes. With less than
// analytics.MinActiveMinutes of history it judges by ewma instead, and says so.
func (r *AnalyticsReconciler) detectVector(ctx context.Context, agent, model string, cfg analytics.Config) ([]detectedAnomaly, error) {
	end := r.now().Truncate(analyticsBucket)
	judgeFrom := end.Add(-analyticsLookback * analyticsBucket)
	rows, err := r.trainingRows(ctx, agent, judgeFrom)
	if err != nil {
		return nil, err
	}
	seed := fnv.New64a()
	_, _ = seed.Write([]byte(agent))
	profile, err := analytics.Fit(model, rows, seed.Sum64())
	if err != nil {
		out, derr := r.detect(ctx, agent, analytics.New(analytics.ModelEWMA), cfg)
		for i := range out {
			out[i].Reason = err.Error() + "; judged by ewma"
		}
		return out, derr
	}
	minutes, err := r.vectors(ctx, agent, judgeFrom, end)
	if err != nil {
		return nil, err
	}
	var out []detectedAnomaly
	for i := range analyticsLookback {
		start := judgeFrom.Add(time.Duration(i) * analyticsBucket)
		x, ok := minutes[start.Unix()]
		if !ok {
			continue
		}
		res := profile.Judge(x, cfg)
		if !res.Anomalous {
			continue
		}
		out = append(out, detectedAnomaly{Anomaly: metering.Anomaly{
			Agent: agent, Metric: res.Top, BucketStart: start,
			Value: res.Value, Baseline: res.Baseline, Std: res.Std, Z: res.Score, Model: res.Model, Attribution: res.Attribution,
		}, Threshold: res.Threshold})
	}
	return out, nil
}

// trainingRows is agent's active minutes over the analytics.SeasonDays before to, from the
// hour's cache. Only a week long enough to fit is cached: a young agent's query is small, and
// its history should count as soon as it exists, not an hour later.
func (r *AnalyticsReconciler) trainingRows(ctx context.Context, agent string, to time.Time) ([][]float64, error) {
	hour := to.Truncate(time.Hour)
	r.mu.Lock()
	cached, ok := r.training[agent]
	r.mu.Unlock()
	if ok && cached.hour.Equal(hour) {
		return cached.rows, nil
	}
	minutes, err := r.vectors(ctx, agent, to.Add(-analytics.SeasonDays*24*time.Hour), to)
	if err != nil {
		return nil, err
	}
	rows := make([][]float64, 0, len(minutes))
	for _, x := range minutes {
		rows = append(rows, x)
	}
	// Map order is random; the fit samples rows by index, so sort for a reproducible model.
	slices.SortFunc(rows, func(a, b []float64) int { return slices.Compare(a, b) })
	if len(rows) >= analytics.MinActiveMinutes {
		r.mu.Lock()
		if r.training == nil {
			r.training = map[string]trainingWeek{}
		}
		r.training[agent] = trainingWeek{hour: hour, rows: rows}
		r.mu.Unlock()
	}
	return rows, nil
}

// vectors is agent's active minutes in [from, to) as analytics.Vectors, keyed by the minute's
// Unix time — never by time.Time, whose map key includes its Location: the store's UTC
// minutes and the operator's Local clock are the same instants but different keys.
func (r *AnalyticsReconciler) vectors(ctx context.Context, agent string, from, to time.Time) (map[int64][]float64, error) {
	buckets, err := r.Store.Buckets(ctx, agent, from, to, analyticsBucket)
	if err != nil {
		return nil, err
	}
	blocks, err := r.Store.BlockBuckets(ctx, agent, from, to, analyticsBucket)
	if err != nil {
		return nil, err
	}
	blocked := map[int64]float64{}
	for _, b := range blocks {
		blocked[b.Start.Unix()] = float64(b.Blocks)
	}
	out := map[int64][]float64{}
	for _, b := range buckets {
		start := b.Start.Unix()
		out[start] = analytics.Vector(float64(b.Calls), b.TokensIn, b.TokensOut, b.USD, blocked[start])
		delete(blocked, start)
	}
	for start, n := range blocked {
		out[start] = analytics.Vector(0, 0, 0, 0, n)
	}
	return out, nil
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
	// The seasonal model fits the SeasonDays of complete hours before each judged bucket's own
	// hour. The judged buckets can straddle an hour boundary (a pass just after it re-judges the
	// previous hour's last minutes), so the hours are fetched once for the earliest judged hour
	// and each bucket takes its own window: a window ending at the current hour would fit a
	// minute against its own, still-moving hour (found live, M24b: baseline 8 for a seeded 12).
	nh := analytics.SeasonDays * analytics.SeasonPeriod
	firstJudged := from.Add(time.Duration(analyticsHistory) * analyticsBucket)
	hourBase := firstJudged.Truncate(time.Hour).Add(-time.Duration(nh) * time.Hour)
	hourly := map[string][]float64{}
	if detector.Name() == analytics.ModelSeasonal {
		hourEnd := end.Add(-analyticsBucket).Truncate(time.Hour) // the last judged bucket's hour
		hours, err := r.Store.Buckets(ctx, agent, hourBase, hourEnd, time.Hour)
		if err != nil {
			return nil, err
		}
		total := int(hourEnd.Sub(hourBase) / time.Hour)
		for _, m := range analytics.Metrics {
			hourly[m.Name] = make([]float64, total)
		}
		perMinute := float64(time.Hour / analyticsBucket)
		for _, b := range hours {
			i := int(b.Start.Sub(hourBase) / time.Hour)
			if i < 0 || i >= total {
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
		// This bucket's seasonal window: the nh complete hours before its own hour.
		k := int(start.Truncate(time.Hour).Sub(hourBase)/time.Hour) - nh
		hourlyStart := hourBase.Add(time.Duration(k) * time.Hour).UTC().Hour()
		for _, m := range analytics.Metrics {
			s := series[m.Name]
			var h []float64
			if hs := hourly[m.Name]; hs != nil {
				h = hs[k : k+nh]
			}
			res := detector.Detect(m, analytics.Series{History: s[i-analyticsHistory : i], Hourly: h,
				HourOfDay: start.UTC().Hour(), HourlyStart: hourlyStart}, s[i], cfg)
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
	case analytics.MetricUSD.Name, "usd_per_call":
		return fmt.Sprintf("$%.4f", v)
	case analytics.MetricCalls.Name:
		return fmt.Sprintf("%.1f calls", v)
	case "tokens_in_per_call", "tokens_out_per_call":
		return fmt.Sprintf("%.0f tokens", v)
	case "guardrail_blocks":
		return fmt.Sprintf("%.0f blocks", v)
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
