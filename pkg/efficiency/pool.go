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

package efficiency

import (
	"fmt"
	"math"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/intutic/agent-idp/api/v1beta1"
)

const (
	// idleGPUUtil is the average utilization below which a GPU counts as idle.
	idleGPUUtil = 0.05
	// saturatedWaiting is the share of samples with requests waiting above which a pool is short.
	saturatedWaiting = 0.10
	// halfCardMem is the peak share of a card's memory at which half a card would do.
	halfCardMem = 0.45
	// costlier is how many times what the same tokens cost elsewhere a pool must cost.
	costlier = 1.3
)

// PoolFindings judges one model pool. The second result is why it could not be judged, empty when
// it could.
func PoolFindings(o PoolObservation, w Windows) ([]v1beta1.EfficiencyFinding, string) {
	if o.ReadyFor < w.Idle {
		return nil, v1beta1.ReasonWindowNotElapsed
	}
	reason := ""
	if !o.Requests.Known && (o.GPUs == 0 || !o.GPUUtil.Known) {
		reason = v1beta1.ReasonNoTrafficSignal
	}
	if o.Replicas < 1 {
		return nil, reason
	}
	if f := idlePool(o, w); f != nil {
		return []v1beta1.EfficiencyFinding{*f}, reason
	}
	var found []v1beta1.EfficiencyFinding
	if f := costlierThanExternal(o, w); f != nil {
		found = append(found, *f)
	}
	if o.ReadyFor < w.Sizing {
		return found, reason
	}
	for _, rule := range []func(PoolObservation, Windows) *v1beta1.EfficiencyFinding{replicaFloor, replicaCeiling, oversizedAccelerator} {
		if f := rule(o, w); f != nil {
			found = append(found, *f)
		}
	}
	return found, reason
}

func idlePool(o PoolObservation, w Windows) *v1beta1.EfficiencyFinding {
	f := finding(v1beta1.FindingIdlePool, v1beta1.ConfidenceHigh, w.Idle)
	seen := ""
	switch {
	case o.Requests.Known:
		// A pool too slow for its callers' patience works, but completes nothing.
		if o.Requests.Value != 0 || o.PromptTokens.Value+o.OutputTokens.Value != 0 {
			return nil
		}
		seen = "No requests"
		f.Evidence = evidence("requests", "0")
	case o.GPUs > 0 && o.GPUUtil.Known && o.GPUUtil.Value < idleGPUUtil:
		f.Confidence = v1beta1.ConfidenceMedium
		if o.GPUShared {
			f.Confidence = v1beta1.ConfidenceLow
		}
		seen = "GPUs " + Pct(o.GPUUtil.Value) + " busy"
		f.Evidence = evidence("gpuUtil", Pct(o.GPUUtil.Value))
	default:
		return nil
	}
	f.Evidence = append(f.Evidence, evidence("readyFor", Hours(o.ReadyFor), "replicas", number(o.Replicas))...)
	f.Summary = fmt.Sprintf("%s in %s on %s. ", seen, Hours(w.Idle), replicas(o.Replicas))
	if !o.CanScaleToZero {
		f.Summary += "This backend cannot scale to zero: delete the pool if it is no longer needed."
		return f
	}
	f.Summary += "Let the pool scale to zero when idle."
	f.Patch = `{"spec":{"scaleToZero":true,"autoscaling":{"minReplicas":0}}}`
	f.MonthlySavings = saving(o.Cost.Total, 1)
	return f
}

func replicaFloor(o PoolObservation, w Windows) *v1beta1.EfficiencyFinding {
	// Without a target the pool does not scale on queue depth, so a peak says nothing about replicas.
	if !o.PeakConcurrent.Known || o.TargetQueueDepth < 1 {
		return nil
	}
	n := max(1, int32(math.Ceil(o.PeakConcurrent.Value/float64(o.TargetQueueDepth))))
	if n >= o.MinReplicas {
		return nil
	}
	f := finding(v1beta1.FindingOverProvisionedReplicas, v1beta1.ConfidenceHigh, w.Sizing)
	peak := strconv.FormatFloat(o.PeakConcurrent.Value, 'f', -1, 64)
	f.Summary = fmt.Sprintf("At most %s requests ran or waited at once in %s, which %s can serve. Lower minReplicas from %d to %d.",
		peak, Hours(w.Sizing), replicas(n), o.MinReplicas, n)
	f.Evidence = evidence("peakConcurrent", peak, "targetQueueDepth", number(o.TargetQueueDepth),
		"minReplicas", number(o.MinReplicas), "recommendedMinReplicas", number(n))
	f.Patch = fmt.Sprintf(`{"spec":{"autoscaling":{"minReplicas":%d}}}`, n)
	// A pool still scaling up runs fewer replicas than its floor.
	f.MonthlySavings = saving(o.Cost.Total, min(1, float64(o.MinReplicas-n)/float64(o.Replicas)))
	return f
}

func replicaCeiling(o PoolObservation, w Windows) *v1beta1.EfficiencyFinding {
	if !o.WaitingFraction.Known || o.WaitingFraction.Value <= saturatedWaiting || o.Replicas != o.MaxReplicas {
		return nil
	}
	f := finding(v1beta1.FindingUnderProvisioned, v1beta1.ConfidenceHigh, w.Sizing)
	f.Summary = fmt.Sprintf("Requests waited %s of the time in %s with the pool at its ceiling of %s. Raise maxReplicas to %d; this costs more.",
		Pct(o.WaitingFraction.Value), Hours(w.Sizing), replicas(o.MaxReplicas), o.MaxReplicas+1)
	f.Evidence = evidence("waitingFraction", Pct(o.WaitingFraction.Value), "maxReplicas", number(o.MaxReplicas), "costIncrease", "true")
	f.Patch = fmt.Sprintf(`{"spec":{"autoscaling":{"maxReplicas":%d}}}`, o.MaxReplicas+1)
	return f
}

func oversizedAccelerator(o PoolObservation, w Windows) *v1beta1.EfficiencyFinding {
	if o.GPUs < 1 || o.GPUShared || !o.GPUMemPeak.Known || o.GPUMemPeak.Value > halfCardMem {
		return nil
	}
	f := finding(v1beta1.FindingOversizedAccelerator, v1beta1.ConfidenceMedium, w.Sizing)
	f.Evidence = evidence("gpuMemPeak", Pct(o.GPUMemPeak.Value))
	f.Summary = fmt.Sprintf("GPU memory peaked at %s of the card in %s. ", Pct(o.GPUMemPeak.Value), Hours(w.Sizing))
	switch o.Sharing {
	case "timeslice", "mps", "kai":
		f.Summary += fmt.Sprintf("Share the card (%s, half each) or choose a smaller accelerator class.", o.Sharing)
		f.Patch = fmt.Sprintf(`{"spec":{"hardware":{"fractional":%q,"gpuFraction":"0.5"}}}`, o.Sharing)
		f.MonthlySavings = saving(o.Cost.GPU, 0.5)
	default:
		f.Summary += "Choose an accelerator class with less memory."
	}
	return f
}

func costlierThanExternal(o PoolObservation, w Windows) *v1beta1.EfficiencyFinding {
	here := CostPerMillionTokens(o, w)
	if here == nil || !o.External.Input.Known || !o.External.Output.Known {
		return nil
	}
	there := (o.PromptTokens.Value*o.External.Input.Value + o.OutputTokens.Value*o.External.Output.Value) / w.Idle.Hours()
	if o.PoolCost.Value <= costlier*there {
		return nil
	}
	external := perMillionTokens(there, o, w)
	f := finding(v1beta1.FindingCostlierThanExternal, v1beta1.ConfidenceMedium, w.Idle)
	f.Summary = fmt.Sprintf("A million tokens cost $%s here in %s, and $%s with %s. "+
		"Give the pool more traffic, or send its traffic there if that model answers as well.", dollars(here), Hours(w.Idle), dollars(external), o.External.Model)
	f.Evidence = evidence("costPerMillionTokens", here.String(), "externalCostPerMillionTokens", external.String(), "externalModel", o.External.Model,
		"promptTokens", tokens(o.PromptTokens), "outputTokens", tokens(o.OutputTokens))
	f.MonthlySavings = saving(o.PoolCost, 1-there/o.PoolCost.Value)
	return f
}

// CostPerMillionTokens is what the pool cost over Windows.Idle for each million tokens it read or
// wrote, in USD to two significant digits, and nil when that is not known.
func CostPerMillionTokens(o PoolObservation, w Windows) *resource.Quantity {
	if !o.PoolCost.Known || !o.PromptTokens.Known || !o.OutputTokens.Known || o.PromptTokens.Value+o.OutputTokens.Value <= 0 {
		return nil
	}
	return perMillionTokens(o.PoolCost.Value, o, w)
}

func perMillionTokens(hourly float64, o PoolObservation, w Windows) *resource.Quantity {
	micros := hourly * w.Idle.Hours() / (o.PromptTokens.Value + o.OutputTokens.Value) * 1e12
	if micros >= 100 {
		step := math.Pow(10, math.Floor(math.Log10(micros))-1)
		micros = math.Round(micros/step) * step
	}
	return resource.NewScaledQuantity(int64(math.Round(micros)), resource.Micro)
}

func dollars(q *resource.Quantity) string {
	return strconv.FormatFloat(q.AsApproximateFloat64(), 'f', -1, 64)
}

func tokens(s Sample) string { return strconv.FormatFloat(s.Value, 'f', 0, 64) }

func finding(kind v1beta1.EfficiencyFindingType, confidence v1beta1.EfficiencyConfidence, window time.Duration) *v1beta1.EfficiencyFinding {
	return &v1beta1.EfficiencyFinding{Type: kind, Confidence: confidence, Window: metav1.Duration{Duration: window}}
}

// evidence takes names and values in turn.
func evidence(pairs ...string) []v1beta1.EfficiencyEvidence {
	out := make([]v1beta1.EfficiencyEvidence, 0, len(pairs)/2)
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, v1beta1.EfficiencyEvidence{Name: pairs[i], Value: pairs[i+1]})
	}
	return out
}

// saving is a share of an hourly cost over a month, nil when the cost is not known.
func saving(hourly Sample, share float64) *resource.Quantity {
	if !hourly.Known {
		return nil
	}
	q := Monthly(hourly.Value * share)
	return &q
}

func number(n int32) string { return strconv.Itoa(int(n)) }

func replicas(n int32) string {
	if n == 1 {
		return "1 replica"
	}
	return number(n) + " replicas"
}
