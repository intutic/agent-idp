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
)

const (
	autoencoderHidden = 3
	autoencoderEpochs = 60
	autoencoderRate   = 0.01
	// autoencoderClip bounds training inputs (standardized units) so one extreme minute in the
	// week cannot dominate the fit.
	autoencoderClip = 10
)

// autoencoder is a d→3→d network, tanh hidden layer and linear output, trained by plain
// per-sample SGD on mean squared reconstruction error (ModelAutoencoder). Small enough that
// fitting a week of minutes takes milliseconds and every weight is deterministic in the seed.
type autoencoder struct {
	w1 [][]float64 // hidden × d
	b1 []float64
	w2 [][]float64 // d × hidden
	b2 []float64
}

// fit trains the network and returns the training rows' own scores.
func (a *autoencoder) fit(train [][]float64, rng *rand.Rand) []float64 {
	d := len(train[0])
	a.w1, a.b1 = glorot(autoencoderHidden, d, rng), make([]float64, autoencoderHidden)
	a.w2, a.b2 = glorot(d, autoencoderHidden, rng), make([]float64, d)
	// A feature that never varied in training has no gradient on its input weights, so they
	// would keep their random start and turn a first-ever value into noise in every other
	// feature's reconstruction. Zeroed, the value reaches no hidden unit, the feature's own
	// output keeps the constant it learned, and the value shows up as that feature's error.
	for k := range d {
		constant := true
		for _, row := range train {
			if row[k] != train[0][k] {
				constant = false
				break
			}
		}
		if constant {
			for j := range autoencoderHidden {
				a.w1[j][k] = 0
			}
		}
	}
	x := make([]float64, d)
	hidden, out := make([]float64, autoencoderHidden), make([]float64, d)
	dOut, dHidden := make([]float64, d), make([]float64, autoencoderHidden)
	for range autoencoderEpochs {
		for _, i := range rng.Perm(len(train)) {
			for j, v := range train[i] {
				x[j] = math.Max(-autoencoderClip, math.Min(autoencoderClip, v))
			}
			a.forward(x, hidden, out)
			for k := range d {
				dOut[k] = 2 * (out[k] - x[k]) / float64(d)
			}
			for j := range autoencoderHidden {
				var g float64
				for k := range d {
					g += dOut[k] * a.w2[k][j]
				}
				dHidden[j] = g * (1 - hidden[j]*hidden[j])
			}
			for k := range d {
				for j := range autoencoderHidden {
					a.w2[k][j] -= autoencoderRate * dOut[k] * hidden[j]
				}
				a.b2[k] -= autoencoderRate * dOut[k]
			}
			for j := range autoencoderHidden {
				for k := range d {
					a.w1[j][k] -= autoencoderRate * dHidden[j] * x[k]
				}
				a.b1[j] -= autoencoderRate * dHidden[j]
			}
		}
	}
	scores := make([]float64, len(train))
	for i, x := range train {
		scores[i], _ = a.score(x)
	}
	return scores
}

func (a *autoencoder) forward(x, hidden, out []float64) {
	for j := range hidden {
		z := a.b1[j]
		for k, v := range x {
			z += a.w1[j][k] * v
		}
		hidden[j] = math.Tanh(z)
	}
	for k := range out {
		y := a.b2[k]
		for j, h := range hidden {
			y += a.w2[k][j] * h
		}
		out[k] = y
	}
}

// score is the mean squared reconstruction error; each feature's share is its squared error.
func (a *autoencoder) score(x []float64) (float64, []float64) {
	hidden, out := make([]float64, autoencoderHidden), make([]float64, len(x))
	a.forward(x, hidden, out)
	errs := make([]float64, len(x))
	var total float64
	for k := range x {
		errs[k] = (out[k] - x[k]) * (out[k] - x[k])
		total += errs[k]
	}
	return total / float64(len(x)), errs
}

// glorot is a rows × cols matrix drawn uniformly from ±sqrt(6/(rows+cols)).
func glorot(rows, cols int, rng *rand.Rand) [][]float64 {
	limit := math.Sqrt(6 / float64(rows+cols))
	m := make([][]float64, rows)
	for i := range m {
		m[i] = make([]float64, cols)
		for j := range m[i] {
			m[i][j] = (2*rng.Float64() - 1) * limit
		}
	}
	return m
}
