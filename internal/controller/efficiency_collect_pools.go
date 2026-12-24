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
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/hardware"
	"github.com/intutic/agent-idp/pkg/backends/vllmstandalone"
	"github.com/intutic/agent-idp/pkg/efficiency"
	"github.com/intutic/agent-idp/pkg/litellm"
)

// collectPools judges every ModelPool.
func (e *EfficiencyEvaluator) collectPools(ctx context.Context, s *evalSnapshot) ([]targetResult, error) {
	var pools platformv1beta1.ModelPoolList
	if err := e.Client.List(ctx, &pools); err != nil {
		return nil, fmt.Errorf("listing ModelPools: %w", err)
	}
	inv := &platformv1beta1.PlatformInventory{}
	if err := e.Client.Get(ctx, client.ObjectKey{Name: "cluster"}, inv); client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("reading the PlatformInventory: %w", err)
	}
	s.accelerators = inv.Status.Accelerators
	prices, failed := e.modelPrices(ctx, pools.Items)
	out := make([]targetResult, 0, len(pools.Items))
	for i := range pools.Items {
		pool := &pools.Items[i]
		if pool.DeletionTimestamp != nil {
			continue
		}
		o, cost := s.observePool(pool)
		o.PoolCost = cost.Total
		o.External.Model = pool.Annotations[platformv1beta1.AnnotationCompareModel]
		if p, ok := prices[o.External.Model]; ok {
			o.External.Input, o.External.Output = efficiency.Known(p.InputPerToken), efficiency.Known(p.OutputPerToken)
		}
		findings, reason := efficiency.PoolFindings(o, s.windows)
		out = append(out, targetResult{owner: pool, findings: findings, reason: reason, cost: cost,
			perToken: efficiency.CostPerMillionTokens(o, s.windows)})
	}
	if failed != nil {
		return out, failed
	}
	return out, nil
}

// maxCompareModel is the longest model name looked up: a finding's summary has to hold it.
const maxCompareModel = 100

// modelPrices is what the router's models cost, asked only when one of pools names a model.
func (e *EfficiencyEvaluator) modelPrices(ctx context.Context, pools []platformv1beta1.ModelPool) (map[string]litellm.ModelPrice, *sourceError) {
	if e.Prices == nil || !slices.ContainsFunc(pools, func(p platformv1beta1.ModelPool) bool {
		model := p.Annotations[platformv1beta1.AnnotationCompareModel]
		return model != "" && len(model) <= maxCompareModel
	}) {
		return nil, nil
	}
	prices, err := askSource(ctx, func(ctx context.Context, _ time.Duration) (map[string]litellm.ModelPrice, error) {
		return e.Prices.ModelPrices(ctx)
	}, 0)
	if err != nil {
		return nil, &sourceError{"LiteLLM", err}
	}
	maps.DeleteFunc(prices, func(model string, _ litellm.ModelPrice) bool { return len(model) > maxCompareModel })
	return prices, nil
}

// observePool is what was measured about pool, and what all of its pods cost. The observation's own
// cost leaves out a RayService's head, which stays when the pool scales to zero.
func (s *evalSnapshot) observePool(pool *platformv1beta1.ModelPool) (efficiency.PoolObservation, efficiency.Cost) {
	o := efficiency.PoolObservation{
		CanScaleToZero:   pool.Spec.Serving.Mode != servingModeStandalone || (s.standaloneToZero && canScaleToZero(pool)),
		MinReplicas:      pool.Spec.Autoscaling.MinReplicas,
		MaxReplicas:      pool.Spec.Autoscaling.MaxReplicas,
		TargetQueueDepth: pool.Spec.Autoscaling.TargetQueueDepth,
	}
	if c := meta.FindStatusCondition(pool.Status.Conditions, platformv1beta1.ConditionServing); c != nil && c.Status == metav1.ConditionTrue {
		o.ReadyFor = s.now.Sub(c.LastTransitionTime.Time)
	}

	// A Standalone pool's replicas are known by name after they are gone. Of any other pod nothing is
	// left, so what the pool did is known only for as long as its youngest pod has run.
	replica := regexp.MustCompile("^" + regexp.QuoteMeta(vllmstandalone.DeploymentName(pool)) + deploymentPodSuffix + "$")
	pods := s.podsOf(pool)
	var replicas, ready []corev1.Pod
	live := map[string]bool{}
	for _, p := range pods {
		live[p.Name] = true
		if !replica.MatchString(p.Name) {
			o.ReadyFor = min(o.ReadyFor, s.now.Sub(p.CreationTimestamp.Time))
		}
		if p.Labels["ray.io/node-type"] == "head" {
			continue
		}
		replicas = append(replicas, p)
		if podReady(&p) {
			ready = append(ready, p)
		}
	}
	o.Replicas = int32(len(ready)) //nolint:gosec // a pool's pods
	o.Cost = s.costOf(replicas)
	for key := range s.util[signalSeen] {
		namespace, name, _ := strings.Cut(key, "/")
		if namespace == pool.Namespace && !live[name] && replica.MatchString(name) {
			replicas = append(replicas, corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})
		}
	}

	// A ready replica that was not measured may be the busy one: the pool's figure is then unknown.
	measured := func(signal string, agg func([]float64) float64) efficiency.Sample {
		for i := range ready {
			if _, ok := s.util[signal][client.ObjectKeyFromObject(&ready[i]).String()]; !ok {
				return efficiency.Sample{}
			}
		}
		return s.sample(signal, replicas, agg)
	}
	o.Requests = measured(signalRequests, sum)
	o.PromptTokens = measured(signalPromptTokens, sum)
	o.OutputTokens = measured(signalOutputTokens, sum)
	// shortcut: sum of per-pod peaks, which overstates the pool's; exact needs a pool label on the series
	o.PeakConcurrent = measured(signalPeakConcurrent, sum)
	o.WaitingFraction = measured(signalWaitingFraction, slices.Max[[]float64])
	o.GPUUtil = measured(signalGPUUtil, func(v []float64) float64 { return sum(v) / float64(len(v)) })
	o.GPUMemPeak = measured(signalGPUMemPeak, slices.Max[[]float64])
	if seen := s.sample(signalSeen, replicas, slices.Max[[]float64]); seen.Known {
		o.ReadyFor = min(o.ReadyFor, time.Duration(seen.Value*float64(time.Second)))
	}

	if hw := pool.Spec.Hardware; hw != nil && hw.Accelerator != "" && hw.Accelerator != "none" {
		o.GPUs = max(hw.Count, 1) * o.Replicas
		o.GPUShared = hw.Fractional != "" && hw.Fractional != "none"
		o.Sharing = s.sharingFor(pool)
	}
	return o, s.costOf(pods)
}

// sharingFor is how pool could run on a share of its GPU here, or empty: a share is of one GPU, a MIG
// slice's size is not the pool's to choose, and KAI shares GPUs between Standalone pools only.
func (s *evalSnapshot) sharingFor(pool *platformv1beta1.ModelPool) string {
	if pool.Spec.Hardware.Count > 1 {
		return ""
	}
	for _, a := range s.accelerators {
		if a.Class != pool.Spec.Hardware.Accelerator {
			continue
		}
		switch a.Sharing {
		case "timeslice", "mps":
			return a.Sharing
		case hardware.FractionalKAI:
			if pool.Spec.Serving.Mode == servingModeStandalone {
				return a.Sharing
			}
		}
	}
	return ""
}

func sum(values []float64) float64 {
	var total float64
	for _, v := range values {
		total += v
	}
	return total
}
