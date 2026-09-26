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

package analytics

import (
	"fmt"
	"math"
)

// The per-metric models, matching TelemetryPolicy.spec.analytics.model (the multivariate ones
// are in multivariate.go). Both are deterministic and explain every verdict with the same
// value/baseline/std/z numbers; they differ in what "baseline" means.
const (
	// ModelEWMA judges a minute against an exponentially weighted mean of the preceding hour
	// (the M24 detector). It is blind to the time of day: the first busy minute of every
	// morning looks like a burst.
	ModelEWMA = "ewma"
	// ModelSeasonal judges a minute against an additive Holt-Winters fit (level + a 24-hour
	// seasonal component, no trend) of the agent's hourly means over the preceding SeasonDays
	// days, so an agent with a daily rhythm is compared with itself at the same hour. It needs
	// SeasonDays of history and falls back to ModelEWMA, saying so, until it has them.
	ModelSeasonal = "seasonal"

	// SeasonDays is how many days of hourly history the seasonal model fits.
	SeasonDays = 7
	// SeasonPeriod is the seasonal cycle in hours.
	SeasonPeriod = 24
)

// Series is one agent's history for judging one bucket.
type Series struct {
	// History is the preceding minutes, oldest first, one entry per bucket, idle minutes as
	// zeros — the EWMA model's whole input.
	History []float64
	// Hourly is the preceding complete hours as per-minute means, oldest first, one entry per
	// hour, ending with the last complete hour before the judged bucket. The seasonal model's
	// input; the EWMA model ignores it.
	Hourly []float64
	// HourOfDay is the judged bucket's hour (0-23, UTC), indexing the seasonal component.
	HourOfDay int
	// HourlyStart is Hourly[0]'s hour of day (0-23, UTC). The fit indexes its seasonal
	// component by position in the series, so this is what ties a position to an hour.
	HourlyStart int
}

// Detector judges one value of one metric against a Series.
type Detector interface {
	// Name is the model name the verdict carries (Result.Model, agent_anomalies.model).
	Name() string
	Detect(m Metric, s Series, value float64, cfg Config) Result
}

// New returns the Detector for a model name; unknown and empty names get ModelEWMA.
func New(model string) Detector {
	if model == ModelSeasonal {
		return seasonalDetector{}
	}
	return ewmaDetector{}
}

type ewmaDetector struct{}

func (ewmaDetector) Name() string { return ModelEWMA }

func (ewmaDetector) Detect(m Metric, s Series, value float64, cfg Config) Result {
	res := Detect(m, s.History, value, cfg)
	res.Model = ModelEWMA
	return res
}

type seasonalDetector struct{}

func (seasonalDetector) Name() string { return ModelSeasonal }

// Detect fits level and seasonal components to s.Hourly and judges value against the fitted
// expectation for s.HourOfDay. The residual spread of the hourly fit is the standard
// deviation, floored like the EWMA model's (a single minute is noisier than an hourly mean,
// which the count-metric Poisson floor and the relative floor absorb).
func (seasonalDetector) Detect(m Metric, s Series, value float64, cfg Config) Result {
	need := SeasonDays * SeasonPeriod
	if len(s.Hourly) < need {
		res := Detect(m, s.History, value, cfg)
		res.Model = ModelEWMA
		res.Reason = joinReason(fmt.Sprintf("seasonal model needs %d days of hourly history, has %d hours: judged by ewma", SeasonDays, len(s.Hourly)), res.Reason)
		return res
	}
	hourly := s.Hourly[len(s.Hourly)-need:]
	active := 0
	for _, h := range hourly {
		if h > 0 {
			active++
		}
	}
	if active < cfg.Warmup {
		return Result{Value: value, Model: ModelSeasonal, Reason: fmt.Sprintf("warming up: %d of %d active hours", active, cfg.Warmup)}
	}

	level, season, residualStd := holtWinters(hourly, cfg.Alpha, cfg.Gamma)
	// season[i] is the hour that is i hours after the (trimmed) series' first.
	first := (s.HourlyStart + len(s.Hourly) - need) % SeasonPeriod
	baseline := math.Max(level+season[((s.HourOfDay-first)%SeasonPeriod+SeasonPeriod)%SeasonPeriod], 0)
	std := math.Max(residualStd, m.MinStd)
	std = math.Max(std, cfg.RelativeFloor*baseline)
	if m.Counting {
		std = math.Max(std, math.Sqrt(baseline))
	}
	z := (value - baseline) / std
	return Result{
		Value: value, Baseline: baseline, Std: std, Z: z, Model: ModelSeasonal,
		Anomalous: z >= cfg.Threshold && value >= cfg.MinRatio*baseline,
	}
}

// holtWinters fits additive level + seasonal components (no trend) to xs, whose length is a
// whole number of SeasonPeriod-long seasons, oldest first. The first season initialises the
// level (its mean) and the seasonal indices (each hour's mean across all seasons minus that
// season's mean); the remaining seasons are smoothed through, and the root-mean-square
// one-step residual over them is the fit's standard deviation.
func holtWinters(xs []float64, alpha, gamma float64) (level float64, season [SeasonPeriod]float64, residualStd float64) {
	seasons := len(xs) / SeasonPeriod
	for d := range seasons {
		day := xs[d*SeasonPeriod : (d+1)*SeasonPeriod]
		dayMean := mean(day)
		for h, x := range day {
			season[h] += (x - dayMean) / float64(seasons)
		}
	}
	level = mean(xs[:SeasonPeriod])

	var sumSq float64
	n := 0
	for t := SeasonPeriod; t < len(xs); t++ {
		h := t % SeasonPeriod
		forecast := level + season[h]
		residual := xs[t] - forecast
		sumSq += residual * residual
		n++
		level = alpha*(xs[t]-season[h]) + (1-alpha)*level
		season[h] = gamma*(xs[t]-level) + (1-gamma)*season[h]
	}
	if n > 0 {
		residualStd = math.Sqrt(sumSq / float64(n))
	}
	return level, season, residualStd
}

func mean(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	var sum float64
	for _, x := range xs {
		sum += x
	}
	return sum / float64(len(xs))
}

func joinReason(a, b string) string {
	if b == "" {
		return a
	}
	return a + "; " + b
}
