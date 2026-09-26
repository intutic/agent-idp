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

// agentMinute is one minute of a plausible agent: Poisson calls, each with a ~800-token prompt
// and a ~200-token reply, priced like a mid-size model, and a rare guardrail block.
func agentMinute(r *rand.Rand, callsMean, replyScale float64) []float64 {
	calls := poisson(r, callsMean)
	var in, out float64
	for range int(calls) {
		in += math.Max(50, 800+150*r.NormFloat64())
		out += math.Max(10, replyScale*(200+60*r.NormFloat64()))
	}
	blocks := 0.0
	if calls > 0 && r.Float64() < 0.01 {
		blocks = 1
	}
	return Vector(calls, in, out, in*2.5e-6+out*1e-5, blocks)
}

// week is the active minutes of seven days of agentMinute.
func week(r *rand.Rand, callsMean float64) [][]float64 {
	var rows [][]float64
	for range 7 * 24 * 60 {
		if m := agentMinute(r, callsMean, 1); m[0] > 0 {
			rows = append(rows, m)
		}
	}
	return rows
}

func TestMultivariate_FalsePositiveRate(t *testing.T) {
	for _, model := range []string{ModelIForest, ModelAutoencoder} {
		for _, mean := range []float64{1, 3, 10} {
			r := rand.New(rand.NewPCG(24, 2026))
			p, err := Fit(model, week(r, mean), 7)
			if err != nil {
				t.Fatal(err)
			}
			cfg := ConfigFor(SensitivityMedium)
			judged, flagged := 0, 0
			for range 20000 {
				m := agentMinute(r, mean, 1)
				if m[0] == 0 {
					continue
				}
				judged++
				if p.Judge(m, cfg).Anomalous {
					flagged++
				}
			}
			t.Logf("%s, mean %.0f calls/min: %d false positives in %d minutes (threshold %.3f)", model, mean, flagged, judged, p.Threshold(cfg))
			if rate := float64(flagged) / float64(judged); rate > 0.0005 {
				t.Errorf("%s, mean %.0f calls/min: %d false positives in %d minutes (%.3f%%)", model, mean, flagged, judged, 100*rate)
			}
		}
	}
}

// TestMultivariate_ShapeTheBaselinesMiss is the reason the models exist: replies five times
// their usual length at an unchanged call rate — the shape of an agent exfiltrating what it
// read. No per-metric series moves far enough for the EWMA model (tokens are summed, the cost
// change is small in absolute terms), but no minute of the week had calls like these.
func TestMultivariate_ShapeTheBaselinesMiss(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 28))
	rows := week(r, 3)
	cfg := ConfigFor(SensitivityMedium)

	// The per-metric view of the same minutes, as the controller would feed ModelEWMA.
	history := map[string][]float64{}
	for _, row := range rows[len(rows)-60:] {
		history["calls"] = append(history["calls"], row[0])
		history["tokens"] = append(history["tokens"], row[0]*(row[1]+row[2]))
		history["usd"] = append(history["usd"], row[0]*row[3])
	}
	exfilTotals := map[string]float64{"calls": 3, "tokens": 2400 + 3000, "usd": 2400*2.5e-6 + 3000*1e-5}
	exfil := Vector(3, 2400, 3000, exfilTotals["usd"], 0)
	for name, m := range map[string]Metric{"calls": MetricCalls, "tokens": MetricTokens, "usd": MetricUSD} {
		value := exfilTotals[name]
		if res := Detect(m, history[name], value, cfg); res.Anomalous {
			t.Fatalf("ewma flags %s (z=%.1f): the case no longer shows what ewma misses", name, res.Z)
		}
	}

	for _, model := range []string{ModelIForest, ModelAutoencoder} {
		p, err := Fit(model, rows, 11)
		if err != nil {
			t.Fatal(err)
		}
		res := p.Judge(exfil, cfg)
		t.Logf("%s: score %.3f (threshold %.3f), %s", model, res.Score, res.Threshold, Explain(res.Attribution))
		if !res.Anomalous {
			t.Errorf("%s does not flag five-times replies at the usual call rate: score %.3f < %.3f", model, res.Score, res.Threshold)
		}
		// Cost per call rises with the reply length, so the two share the blame; nothing else
		// moved.
		if share := res.Attribution["tokens_out_per_call"] + res.Attribution["usd_per_call"]; share < 0.8 {
			t.Errorf("%s attributes only %.0f%% to reply length and cost per call (%s)", model, 100*share, Explain(res.Attribution))
		}
		if res.Top == "tokens_out_per_call" && (res.Value != 1000 || res.Baseline < 150 || res.Baseline > 250) {
			t.Errorf("%s explains with value %.0f against baseline %.0f; want the minute's 1000 tokens per reply against the week's ~200",
				model, res.Value, res.Baseline)
		}
		if ordinary := p.Judge(Vector(3, 2400, 600, 2400*2.5e-6+600*1e-5, 0), cfg); ordinary.Anomalous {
			t.Errorf("%s flags an ordinary minute: score %.3f", model, ordinary.Score)
		}
	}
}

// A guardrail block on an agent whose week never had one: the autoencoder sees the new
// feature; the isolation forest cannot split on a feature that never varied (documented).
func TestAutoencoder_FirstGuardrailBlock(t *testing.T) {
	r := rand.New(rand.NewPCG(9, 9))
	rows := week(r, 3)
	for _, row := range rows {
		row[4] = 0
	}
	p, err := Fit(ModelAutoencoder, rows, 3)
	if err != nil {
		t.Fatal(err)
	}
	res := p.Judge(Vector(3, 2400, 600, 0.012, 4), ConfigFor(SensitivityMedium))
	if !res.Anomalous || res.Top != "guardrail_blocks" {
		t.Errorf("four blocks in a minute on a never-blocked agent: anomalous=%v top=%s (%s)", res.Anomalous, res.Top, Explain(res.Attribution))
	}
}

func TestMultivariate_DeterministicAndIdleQuiet(t *testing.T) {
	rows := week(rand.New(rand.NewPCG(1, 1)), 3)
	for _, model := range []string{ModelIForest, ModelAutoencoder} {
		a, _ := Fit(model, rows, 42)
		b, _ := Fit(model, rows, 42)
		x := Vector(3, 2400, 3000, 0.036, 0)
		if ra, rb := a.Judge(x, ConfigFor(SensitivityMedium)), b.Judge(x, ConfigFor(SensitivityMedium)); ra.Score != rb.Score || ra.Threshold != rb.Threshold {
			t.Errorf("%s: two fits with one seed differ: %.6f/%.6f vs %.6f/%.6f", model, ra.Score, ra.Threshold, rb.Score, rb.Threshold)
		}
		if res := a.Judge(make([]float64, len(Features)), ConfigFor(SensitivityHigh)); res.Anomalous || res.Score != 0 {
			t.Errorf("%s judges an idle minute: %+v", model, res)
		}
	}
	if _, err := Fit(ModelIForest, rows[:MinActiveMinutes-1], 1); err == nil {
		t.Error("fitting on less than MinActiveMinutes of history must fail")
	}
}

func TestMultivariate_SensitivityOrdering(t *testing.T) {
	p, _ := Fit(ModelIForest, week(rand.New(rand.NewPCG(2, 2)), 3), 1)
	low, medium, high := p.Threshold(ConfigFor(SensitivityLow)), p.Threshold(ConfigFor(SensitivityMedium)), p.Threshold(ConfigFor(SensitivityHigh))
	if low <= medium || medium <= high {
		t.Errorf("thresholds low %.3f, medium %.3f, high %.3f: want low > medium > high", low, medium, high)
	}
}
