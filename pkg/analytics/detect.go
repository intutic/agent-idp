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

// Package analytics is M24's behavioral anomaly detection: deterministic, dependency-free
// detectors that compare an agent's latest per-minute activity with a baseline of its own
// history — an exponentially weighted mean of the last hour (ModelEWMA), or an additive
// Holt-Winters fit of its daily rhythm (ModelSeasonal, seasonal.go) — plus two multivariate
// models that learn the shape of a normal minute from the agent's last week (ModelIForest,
// ModelAutoencoder, multivariate.go). Every verdict is reproducible from the numbers (the
// learned models are seeded), and every one is explained: the per-metric models by value,
// baseline and z, the multivariate ones by each feature's share of the score.
//
// Signals, stated plainly: the per-metric models score what usage_events records per agent —
// LLM calls, tokens, and cost; the multivariate models add tokens in and out per call and
// guardrail blocks from decision_logs (recorded only where a TelemetryPolicy sets
// decisionLogs). Egress destinations are not scored: nothing records them per agent.
package analytics

import (
	"fmt"
	"math"
)

// Metric describes one per-minute series.
type Metric struct {
	// Name identifies the series (calls, tokens, usd).
	Name string
	// MinStd is the smallest standard deviation the detector will assume: below it, ordinary
	// small-number noise would read as a huge z-score against a nearly flat baseline.
	MinStd float64
	// Counting marks count-valued series (calls), whose natural noise is Poisson — so the
	// standard deviation is at least the square root of the mean.
	Counting bool
}

// The series v1 scores.
var (
	// calls' floor of 2 is calibrated against Poisson traffic (TestDetect_FalsePositiveRate):
	// with a floor of 1, an agent averaging one call a minute tripped medium sensitivity in
	// about 0.26% of minutes — several false alarms a day — because Poisson's upper tail is
	// heavy at small means.
	MetricCalls  = Metric{Name: "calls", MinStd: 2, Counting: true}
	MetricTokens = Metric{Name: "tokens", MinStd: 25}
	MetricUSD    = Metric{Name: "usd", MinStd: 0.01}
	Metrics      = []Metric{MetricCalls, MetricTokens, MetricUSD}
)

// Config tunes the detector.
type Config struct {
	// Threshold is the z-score at or above which a value is anomalous.
	Threshold float64
	// MinRatio additionally requires value >= MinRatio × baseline, so a high z-score over a
	// tiny absolute change on a very steady series doesn't fire.
	MinRatio float64
	// RelativeFloor bounds the assumed standard deviation below by this fraction of the
	// baseline, for continuous series whose variance scales with volume.
	RelativeFloor float64
	// Alpha is the EWMA smoothing factor: larger follows recent history faster.
	Alpha float64
	// Warmup is how many active (non-zero) history buckets a baseline needs before any value
	// is judged — a brand-new agent's first traffic has nothing to deviate from.
	Warmup int
	// Gamma is the seasonal model's smoothing factor for its hourly seasonal indices.
	Gamma float64
	// Quantile and Extension set a multivariate model's threshold from its own training
	// scores: the Quantile, pushed Extension × (quantile − median) further out.
	Quantile, Extension float64
}

// Sensitivity levels, matching TelemetryPolicy.spec.analytics.sensitivity.
const (
	SensitivityLow    = "low"
	SensitivityMedium = "medium"
	SensitivityHigh   = "high"
)

// ConfigFor returns the detector configuration for a sensitivity; unknown values get medium.
func ConfigFor(sensitivity string) Config {
	c := Config{MinRatio: 2, RelativeFloor: 0.25, Alpha: 0.1, Warmup: 5, Gamma: 0.3}
	switch sensitivity {
	case SensitivityHigh:
		c.Threshold, c.Quantile, c.Extension = 4, 0.995, 0.1
	case SensitivityLow:
		c.Threshold, c.Quantile, c.Extension = 7, 0.9999, 0.5
		c.MinRatio = 3
	default:
		c.Threshold, c.Quantile, c.Extension = 5, 0.999, 0.25
	}
	return c
}

// Result is one detection verdict, with the numbers that produced it.
type Result struct {
	Value, Baseline, Std, Z float64
	Anomalous               bool
	// Reason explains a non-anomalous verdict that wasn't judged at all (warmup), or a
	// seasonal judgement that fell back to ewma.
	Reason string
	// Model is the model that judged (ModelEWMA or ModelSeasonal); empty from Detect itself.
	Model string
}

// Detect is the EWMA model: it judges value against history (oldest first, one entry per
// bucket, zeros included — idle minutes are part of an agent's normal behavior).
func Detect(m Metric, history []float64, value float64, cfg Config) Result {
	active := 0
	for _, h := range history {
		if h > 0 {
			active++
		}
	}
	if active < cfg.Warmup {
		return Result{Value: value, Reason: fmt.Sprintf("warming up: %d of %d active minutes", active, cfg.Warmup)}
	}

	mean, variance := ewma(history, cfg.Alpha)
	std := math.Max(math.Sqrt(variance), m.MinStd)
	std = math.Max(std, cfg.RelativeFloor*mean)
	if m.Counting {
		std = math.Max(std, math.Sqrt(math.Max(mean, 0)))
	}
	z := (value - mean) / std
	return Result{
		Value: value, Baseline: mean, Std: std, Z: z,
		Anomalous: z >= cfg.Threshold && value >= cfg.MinRatio*mean,
	}
}

// ewma returns the exponentially weighted mean and variance of xs (West's incremental form).
func ewma(xs []float64, alpha float64) (mean, variance float64) {
	if len(xs) == 0 {
		return 0, 0
	}
	mean = xs[0]
	for _, x := range xs[1:] {
		diff := x - mean
		incr := alpha * diff
		mean += incr
		variance = (1 - alpha) * (variance + diff*incr)
	}
	return mean, variance
}
