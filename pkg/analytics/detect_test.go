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
	"math"
	"math/rand/v2"
	"testing"
)

// hour repeats pattern into 60 one-minute buckets — a full baseline window.
func hour(pattern ...float64) []float64 {
	out := make([]float64, 0, 60)
	for len(out) < 60 {
		out = append(out, pattern...)
	}
	return out[:60]
}

func TestDetect(t *testing.T) {
	medium := ConfigFor(SensitivityMedium)
	steadyCalls := hour(2, 3, 1, 2, 4, 2, 0, 3)
	steadyTokens := hour(500, 650, 400, 520, 610, 480)
	cases := []struct {
		name      string
		metric    Metric
		history   []float64
		value     float64
		cfg       Config
		anomalous bool
	}{
		{"ordinary call jitter", MetricCalls, steadyCalls, 5, medium, false},
		{"call burst", MetricCalls, steadyCalls, 30, medium, true},
		{"ordinary token jitter", MetricTokens, steadyTokens, 800, medium, false},
		{"token burst", MetricTokens, steadyTokens, 4000, medium, true},
		{"new agent: no baseline yet", MetricCalls, []float64{0, 0, 3, 0}, 50, medium, false},
		{"dormant agent below warmup", MetricCalls, append(make([]float64, 56), 1, 1, 1, 1), 50, medium, false},
		{"quiet after activity is not anomalous", MetricCalls, steadyCalls, 0, medium, false},
		{"flat series: tiny absolute change is not anomalous", MetricUSD, hour(0.001), 0.02, medium, false},
		{"flat series: large change is", MetricUSD, hour(0.001), 0.5, medium, true},
	}
	for _, tc := range cases {
		got := Detect(tc.metric, tc.history, tc.value, tc.cfg)
		if got.Anomalous != tc.anomalous {
			t.Errorf("%s: anomalous=%v (z=%.2f baseline=%.2f std=%.2f reason=%q), want %v",
				tc.name, got.Anomalous, got.Z, got.Baseline, got.Std, got.Reason, tc.anomalous)
		}
	}
}

func TestDetect_SensitivityOrdering(t *testing.T) {
	history := hour(10, 12, 9, 11, 10, 8)
	flagged := func(s string, v float64) bool { return Detect(MetricCalls, history, v, ConfigFor(s)).Anomalous }
	// 25 calls against a ~10/min baseline: high flags it, medium and low don't.
	if !flagged(SensitivityHigh, 25) || flagged(SensitivityMedium, 25) || flagged(SensitivityLow, 25) {
		t.Errorf("25 calls: high=%v medium=%v low=%v", flagged(SensitivityHigh, 25), flagged(SensitivityMedium, 25), flagged(SensitivityLow, 25))
	}
	if !flagged(SensitivityLow, 60) {
		t.Error("60 calls: even low sensitivity should flag a 6x burst")
	}
	if ConfigFor("bogus") != ConfigFor(SensitivityMedium) {
		t.Error("unknown sensitivity must fall back to medium")
	}
}

// poisson draws from a Poisson distribution (Knuth; fine for small means).
func poisson(r *rand.Rand, mean float64) float64 {
	l, k, p := math.Exp(-mean), 0.0, 1.0
	for {
		p *= r.Float64()
		if p <= l {
			return k
		}
		k++
	}
}

// TestDetect_FalsePositiveRate replays long runs of ordinary Poisson traffic at several
// volumes, sliding the detector over every minute, and bounds the false-positive rate. The
// seed is fixed, so the result is deterministic; the bound documents what "quiet" means.
func TestDetect_FalsePositiveRate(t *testing.T) {
	r := rand.New(rand.NewPCG(24, 2026))
	cfg := ConfigFor(SensitivityMedium)
	for _, mean := range []float64{1, 3, 10, 40} {
		series := make([]float64, 2000)
		for i := range series {
			series[i] = poisson(r, mean)
		}
		judged, flagged := 0, 0
		for i := 60; i < len(series); i++ {
			res := Detect(MetricCalls, series[i-60:i], series[i], cfg)
			if res.Reason == "" {
				judged++
			}
			if res.Anomalous {
				flagged++
			}
		}
		t.Logf("mean %.0f calls/min: %d false positives in %d minutes", mean, flagged, judged)
		if rate := float64(flagged) / float64(judged); rate > 0.0005 {
			t.Errorf("mean %.0f calls/min: %d false positives in %d minutes (%.3f%%)", mean, flagged, judged, 100*rate)
		}
	}
}
