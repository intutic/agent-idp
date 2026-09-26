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
	"cmp"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
)

// The multivariate ("black-box") models judge one agent-minute as a vector of every signal at
// once, so they catch a change of shape the per-metric models cannot see: replies four times
// longer at an unchanged call rate, or guardrail blocks on an agent that never had one. They
// learn "normal" from the agent's own last week instead of assuming a distribution, and each
// verdict still comes with an explanation — every feature's share of the score (Attribution) —
// and the top feature's value against its median, so an Event says what moved.
const (
	// ModelIForest is an isolation forest (Liu, Ting & Zhou, 2008): a point is anomalous when
	// random axis-parallel splits isolate it in few steps. Attribution credits each split on
	// the point's path by how much of the node it cut away, weighted by how short the path is
	// — the depth-based feature importance of Local-DIFFI (Carletti et al., 2023). It cannot
	// split a feature that never varied in training, so it is blind to a first-ever value of
	// such a feature (the autoencoder is not).
	ModelIForest = "iforest"
	// ModelAutoencoder is a small dense autoencoder (d→3→d, tanh): it learns to reconstruct
	// the week's minutes through a three-number bottleneck, so a minute whose features break
	// their usual relationships reconstructs badly. The score is the mean squared
	// reconstruction error; attribution is each feature's share of it.
	ModelAutoencoder = "autoencoder"

	// MinActiveMinutes is how many active minutes of history a multivariate model needs
	// before it judges; until then the agent is judged by ModelEWMA, which says so.
	MinActiveMinutes = 240
	// MaxTrainingRows bounds the training sample (a week has 10080 minutes).
	MaxTrainingRows = 4096
)

// Feature is one element of the per-minute vector.
type Feature struct {
	Name string
	// Eps is the feature's scale of "nothing": the ratio guard adds it to both sides, so a
	// change from 0 to 1 is not an infinite ratio.
	Eps float64
	// MinScale floors the feature's robust spread in log units: 0.1 is a 10% change for a
	// continuous feature; a small count (calls, blocks) moves in whole steps, and one step on a
	// feature that rarely moves must not read as a many-sigma event.
	MinScale float64
}

// Features is the vector every multivariate model sees, in order. Sizes are per call, not per
// minute: a minute's totals mostly measure how many calls landed in it (the per-metric models
// already judge that), while the size of each call is the agent's shape — and at a Poisson
// call rate, per-minute totals hide a change of shape entirely.
var Features = []Feature{
	{Name: "calls", Eps: 1, MinScale: 0.5},
	{Name: "tokens_in_per_call", Eps: 1, MinScale: 0.1},
	{Name: "tokens_out_per_call", Eps: 1, MinScale: 0.1},
	{Name: "usd_per_call", Eps: 1e-4, MinScale: 0.1},
	// KILL, HIJACK and HOLD_DENIED verdicts in decision_logs; zero unless the agent's
	// TelemetryPolicy sets decisionLogs.
	{Name: "guardrail_blocks", Eps: 1, MinScale: 0.5},
}

// Vector is one minute's Features from its totals.
func Vector(calls, tokensIn, tokensOut, usd, blocks float64) []float64 {
	perCall := func(v float64) float64 {
		if calls <= 0 {
			return 0
		}
		return v / calls
	}
	return []float64{calls, perCall(tokensIn), perCall(tokensOut), perCall(usd), blocks}
}

// IsVector reports whether model names a multivariate model.
func IsVector(model string) bool { return model == ModelIForest || model == ModelAutoencoder }

// vectorModel is one multivariate model over standardized vectors.
type vectorModel interface {
	// fit learns train and returns the training rows' scores, from which the threshold is set.
	fit(train [][]float64, rng *rand.Rand) []float64
	// score is higher for more anomalous x, with each feature's non-negative share of it.
	score(x []float64) (float64, []float64)
}

// Profile is a model fitted to one agent's history: the model, the standardization it was
// fitted in, the raw medians and spreads that explain a verdict, and the distribution of its
// own training scores, which sets the threshold.
type Profile struct {
	Model  string
	Active int // training rows

	model  vectorModel
	offset []float64 // log offset: the raw median, at least Eps
	center []float64 // median of log(x + offset)
	scale  []float64 // 1.4826 × MAD of log(x + offset), floored
	median []float64 // raw medians
	spread []float64 // raw 1.4826 × MAD, floored at Eps
	scores []float64 // sorted training scores
}

// VectorResult is one multivariate verdict.
type VectorResult struct {
	Score, Threshold float64
	Anomalous        bool
	// Top is the feature with the largest share; Value, Baseline and Std are its raw value,
	// training median and robust spread — the numbers an Event can state.
	Top                  string
	Value, Baseline, Std float64
	Attribution          map[string]float64
	Model                string
}

// Fit fits model to rows (the active minutes' Vectors),
// sampling at most MaxTrainingRows with a generator seeded by seed so a refit of the same
// history is the same model.
func Fit(model string, rows [][]float64, seed uint64) (*Profile, error) {
	if len(rows) < MinActiveMinutes {
		return nil, fmt.Errorf("%s needs %d active minutes of history, has %d", model, MinActiveMinutes, len(rows))
	}
	var m vectorModel
	switch model {
	case ModelIForest:
		m = &iforest{}
	case ModelAutoencoder:
		m = &autoencoder{}
	default:
		return nil, errors.New("not a multivariate model: " + model)
	}
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	if len(rows) > MaxTrainingRows {
		sample := make([][]float64, MaxTrainingRows)
		for i, j := range rng.Perm(len(rows))[:MaxTrainingRows] {
			sample[i] = rows[j]
		}
		rows = sample
	}
	d := len(Features)
	p := &Profile{Model: model, Active: len(rows), model: m, offset: make([]float64, d),
		center: make([]float64, d), scale: make([]float64, d), median: make([]float64, d), spread: make([]float64, d)}
	col := make([]float64, len(rows))
	for f := range d {
		for i, r := range rows {
			col[i] = r[f]
		}
		p.median[f], p.spread[f] = medianMAD(col)
		p.spread[f] = math.Max(p.spread[f], Features[f].Eps)
		// log(x + median): multiplicative changes above the typical size count as in a plain
		// log, while the low end is damped — a 46-token reply against a usual 200 is not the
		// mirror image of a 1000-token one, which a plain log would make it.
		p.offset[f] = math.Max(p.median[f], Features[f].Eps)
		for i, r := range rows {
			col[i] = math.Log(r[f] + p.offset[f])
		}
		p.center[f], p.scale[f] = medianMAD(col)
		p.scale[f] = math.Max(p.scale[f], Features[f].MinScale)
	}
	train := make([][]float64, len(rows))
	for i, r := range rows {
		train[i] = p.standardize(r)
	}
	p.scores = m.fit(train, rng)
	slices.Sort(p.scores)
	return p, nil
}

func (p *Profile) standardize(x []float64) []float64 {
	z := make([]float64, len(x))
	for f, v := range x {
		z[f] = (math.Log(math.Max(v, 0)+p.offset[f]) - p.center[f]) / p.scale[f]
	}
	return z
}

// Threshold is the score at or above which a minute is anomalous at cfg's sensitivity: the
// cfg.Quantile of the training scores, extended past it by cfg.Extension times its distance
// from the median, so the week's own most unusual minutes are not flagged again.
func (p *Profile) Threshold(cfg Config) float64 {
	q := quantile(p.scores, cfg.Quantile)
	ext := cfg.Extension
	if p.Model == ModelIForest {
		ext *= iforestExtensionScale
	}
	return q + ext*(q-quantile(p.scores, 0.5))
}

// iforestExtensionScale: an isolation forest's score is bounded by 1, so its tail is short — a
// minute far past the week's rarest raises it a little, where the autoencoder's error grows
// with the square of the distance. On the Poisson soak (TestMultivariate_FalsePositiveRate),
// 0.4 × the autoencoder's extension gives the two the same false-positive budget.
const iforestExtensionScale = 0.4

// Judge scores x (a minute's Vector). A minute with no activity at all is never
// anomalous. Beyond the threshold, the top feature must also have moved by cfg.MinRatio from
// its median, in either direction — the same guard against large scores over tiny absolute
// changes the per-metric models apply.
func (p *Profile) Judge(x []float64, cfg Config) VectorResult {
	res := VectorResult{Model: p.Model, Threshold: p.Threshold(cfg)}
	if !slices.ContainsFunc(x, func(v float64) bool { return v > 0 }) {
		return res
	}
	var share []float64
	res.Score, share = p.model.score(p.standardize(x))
	top, total := 0, 0.0
	for f, s := range share {
		total += s
		if s > share[top] {
			top = f
		}
	}
	res.Attribution = make(map[string]float64, len(Features))
	for f, s := range share {
		if total > 0 {
			res.Attribution[Features[f].Name] = s / total
		}
	}
	res.Top = Features[top].Name
	res.Value, res.Baseline, res.Std = x[top], p.median[top], p.spread[top]
	eps := Features[top].Eps
	ratio := (math.Max(res.Value, res.Baseline) + eps) / (math.Min(res.Value, res.Baseline) + eps)
	res.Anomalous = res.Score >= res.Threshold && ratio >= cfg.MinRatio
	return res
}

// Explain renders the top three shares, largest first: "tokens_out 71%, calls 18%, usd 9%".
func Explain(attribution map[string]float64) string {
	names := make([]string, 0, len(attribution))
	for name := range attribution {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		if c := cmp.Compare(attribution[b], attribution[a]); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	parts := make([]string, 0, min(3, len(names)))
	for _, name := range names[:min(3, len(names))] {
		parts = append(parts, fmt.Sprintf("%s %.0f%%", name, 100*attribution[name]))
	}
	return strings.Join(parts, ", ")
}

// medianMAD returns the median of xs and 1.4826 × its median absolute deviation (a robust
// standard deviation).
func medianMAD(xs []float64) (float64, float64) {
	sorted := slices.Clone(xs)
	slices.Sort(sorted)
	med := quantile(sorted, 0.5)
	for i, v := range sorted {
		sorted[i] = math.Abs(v - med)
	}
	slices.Sort(sorted)
	return med, 1.4826 * quantile(sorted, 0.5)
}

// quantile of sorted xs, linearly interpolated.
func quantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	pos := q * float64(len(sorted)-1)
	lo := int(math.Floor(pos))
	hi := min(lo+1, len(sorted)-1)
	return sorted[lo] + (pos-float64(lo))*(sorted[hi]-sorted[lo])
}
