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
	iforestTrees     = 100
	iforestSubsample = 256
	eulerGamma       = 0.5772156649015329
)

// iforest is an isolation forest with depth-based per-feature attribution (ModelIForest).
type iforest struct {
	trees []*itree
	psi   int
}

// itree is one isolation tree node; a leaf has no children and remembers how many training
// points reached it (the unbuilt subtree's expected depth is c(size)). An inner node keeps its
// points' range on the split feature, lo and hi.
type itree struct {
	feature     int
	split       float64
	lo, hi      float64
	left, right *itree
	size        int
}

// fit grows the forest and returns each training row's out-of-bag score — from only the trees
// whose subsample left it out. A row scored by a tree that sampled it is isolated by that very
// tree and scores high, which would set the threshold above where fresh minutes ever reach.
// ψ is at most half the rows, so every row has trees that never saw it.
func (f *iforest) fit(train [][]float64, rng *rand.Rand) []float64 {
	f.psi = min(iforestSubsample, len(train)/2)
	limit := int(math.Ceil(math.Log2(float64(f.psi))))
	inBag := make([][]bool, iforestTrees)
	for t := range iforestTrees {
		inBag[t] = make([]bool, len(train))
		rows := make([][]float64, f.psi)
		for i, j := range rng.Perm(len(train))[:f.psi] {
			rows[i] = train[j]
			inBag[t][j] = true
		}
		f.trees = append(f.trees, grow(rows, 0, limit, rng))
	}
	scores := make([]float64, len(train))
	for i, x := range train {
		scores[i], _ = f.scoreWith(x, func(t int) bool { return !inBag[t][i] })
	}
	return scores
}

func grow(rows [][]float64, depth, limit int, rng *rand.Rand) *itree {
	node := &itree{size: len(rows)}
	if depth >= limit || len(rows) <= 1 {
		return node
	}
	d := len(rows[0])
	lo, hi := make([]float64, d), make([]float64, d)
	copy(lo, rows[0])
	copy(hi, rows[0])
	for _, r := range rows[1:] {
		for j, v := range r {
			lo[j], hi[j] = math.Min(lo[j], v), math.Max(hi[j], v)
		}
	}
	var splittable []int
	for j := range d {
		if hi[j] > lo[j] {
			splittable = append(splittable, j)
		}
	}
	if len(splittable) == 0 {
		return node
	}
	node.feature = splittable[rng.IntN(len(splittable))]
	node.lo, node.hi = lo[node.feature], hi[node.feature]
	node.split = node.lo + rng.Float64()*(node.hi-node.lo)
	var left, right [][]float64
	for _, r := range rows {
		if r[node.feature] < node.split {
			left = append(left, r)
		} else {
			right = append(right, r)
		}
	}
	node.left, node.right = grow(left, depth+1, limit, rng), grow(right, depth+1, limit, rng)
	return node
}

// score is 2^(−E[h(x)]/c(ψ)): near 1 for points isolated in few splits, about 0.5 or below
// for ordinary ones. Each split on x's path credits its feature with the fraction of the node
// it cut away from x, divided by the path's length — so the splits that actually isolate x,
// on short paths, dominate.
//
// A plain forest cannot score a point beyond its training range as more unusual than the most
// extreme training point: the query follows that point's path. So each node also asks what
// the forest would have done had x been in the sample — the split would be drawn over the
// range stretched to x, and would fall between x and the node's points with probability
// excess/(excess + range) — and weighs that one-split isolation into the expected path length,
// crediting the split feature in full.
func (f *iforest) score(x []float64) (float64, []float64) {
	return f.scoreWith(x, func(int) bool { return true })
}

func (f *iforest) scoreWith(x []float64, use func(tree int) bool) (float64, []float64) {
	credit := make([]float64, len(x))
	type step struct {
		feature int
		cut     float64
		mass    float64
	}
	var total float64
	used := 0
	for i, t := range f.trees {
		if !use(i) {
			continue
		}
		used++
		var path []step
		node, depth, mass, expected := t, 0, 1.0, 0.0
		for node.left != nil {
			v := x[node.feature]
			if excess := math.Max(node.lo-v, v-node.hi); excess > 0 {
				p := excess / (excess + node.hi - node.lo)
				expected += mass * p * float64(depth+1)
				credit[node.feature] += mass * p / float64(depth+1)
				mass *= 1 - p
			}
			child := node.right
			if v < node.split {
				child = node.left
			}
			path = append(path, step{node.feature, 1 - float64(child.size)/float64(node.size), mass})
			node = child
			depth++
		}
		h := float64(depth) + avgPathLength(node.size)
		expected += mass * h
		total += expected
		if h > 0 {
			for _, s := range path {
				credit[s.feature] += s.mass * s.cut / h
			}
		}
	}
	mean := total / float64(used)
	return math.Pow(2, -mean/avgPathLength(f.psi)), credit
}

// avgPathLength is c(n), the average path length of an unsuccessful search in a binary
// search tree of n points — the expected depth below a leaf that still holds n points.
func avgPathLength(n int) float64 {
	switch {
	case n <= 1:
		return 0
	case n == 2:
		return 1
	}
	return 2*(math.Log(float64(n-1))+eulerGamma) - 2*float64(n-1)/float64(n)
}
