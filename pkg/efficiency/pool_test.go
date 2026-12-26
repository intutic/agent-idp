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
	"encoding/json"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/intutic/agent-idp/api/v1beta1"
)

const day = 24 * time.Hour

var windows = Windows{Idle: day, Sizing: 7 * day, Headroom: 1.2}

// want is one expected finding: its type, confidence, saving ("" for none) and patch.
type want struct {
	kind       v1beta1.EfficiencyFindingType
	confidence v1beta1.EfficiencyConfidence
	savings    string
	patch      string
}

func check(t *testing.T, got []v1beta1.EfficiencyFinding, wants []want) {
	t.Helper()
	if len(got) != len(wants) {
		t.Fatalf("got %d findings %+v, want %d", len(got), got, len(wants))
	}
	for i, f := range got {
		saving := ""
		if f.MonthlySavings != nil {
			saving = f.MonthlySavings.String()
		}
		if g := (want{f.Type, f.Confidence, saving, f.Patch}); g != wants[i] {
			t.Errorf("finding %d = %+v, want %+v", i, g, wants[i])
		}
		wellFormed(t, f)
	}
}

var evidenceName = regexp.MustCompile(`^[a-z][a-zA-Z0-9]*$`)

// wellFormed is what every finding owes its reader and the API's schema.
func wellFormed(t *testing.T, f v1beta1.EfficiencyFinding) {
	t.Helper()
	if f.Summary == "" || len(f.Summary) > 300 {
		t.Errorf("%s: summary of %d characters", f.Type, len(f.Summary))
	}
	if f.Window.Duration <= 0 {
		t.Errorf("%s: no window", f.Type)
	}
	if len(f.Evidence) == 0 || len(f.Evidence) > 12 {
		t.Errorf("%s: %d evidence entries", f.Type, len(f.Evidence))
	}
	for _, e := range f.Evidence {
		if !evidenceName.MatchString(e.Name) || e.Value == "" {
			t.Errorf("%s: evidence %+v", f.Type, e)
		}
	}
	if f.Patch != "" && !json.Valid([]byte(f.Patch)) {
		t.Errorf("%s: patch is not JSON: %s", f.Type, f.Patch)
	}
	if !f.FirstObserved.IsZero() {
		t.Errorf("%s: a rule must leave firstObserved to the evaluator", f.Type)
	}
}

func TestPoolFindings(t *testing.T) {
	// A busy Ray pool of two GPUs at $1 an hour, sized right: no findings.
	busy := func(change func(*PoolObservation)) PoolObservation {
		o := PoolObservation{
			Backend: "RayService", CanScaleToZero: true, ReadyFor: 8 * day,
			Replicas: 2, MinReplicas: 2, MaxReplicas: 4, TargetQueueDepth: 4,
			Requests: Known(900), PeakConcurrent: Known(8), WaitingFraction: Known(0.02),
			GPUs: 2, GPUUtil: Known(0.6), GPUMemPeak: Known(0.8), Sharing: "timeslice",
			Cost: Cost{GPU: Known(0.8), Total: Known(1)},
		}
		change(&o)
		return o
	}
	const (
		toZero = `{"spec":{"scaleToZero":true,"autoscaling":{"minReplicas":0}}}`
		share  = `{"spec":{"hardware":{"fractional":"timeslice","gpuFraction":"0.5"}}}`
	)
	idle := want{v1beta1.FindingIdlePool, v1beta1.ConfidenceHigh, "730", toZero}
	floor := want{v1beta1.FindingOverProvisionedReplicas, v1beta1.ConfidenceHigh, "370", `{"spec":{"autoscaling":{"minReplicas":1}}}`}
	accel := want{v1beta1.FindingOversizedAccelerator, v1beta1.ConfidenceMedium, "290", share}

	compare := func(o *PoolObservation, input, output float64) {
		o.PoolCost, o.PromptTokens, o.OutputTokens = Known(1), Known(24e6), Known(24e6)
		o.External = ExternalPrice{Model: "gpt-small", Input: Known(input / 1e6), Output: Known(output / 1e6)}
	}

	for _, tc := range []struct {
		name   string
		change func(*PoolObservation)
		wants  []want
		reason string
	}{
		{"sized right", func(*PoolObservation) {}, nil, ""},

		{"idle", func(o *PoolObservation) { o.Requests = Known(0) }, []want{idle}, ""},
		{"idle on a backend that cannot scale to zero", func(o *PoolObservation) { o.Requests = Known(0); o.CanScaleToZero = false },
			[]want{{v1beta1.FindingIdlePool, v1beta1.ConfidenceHigh, "", ""}}, ""},
		{"idle at an unknown cost", func(o *PoolObservation) { o.Requests = Known(0); o.Cost = Cost{} },
			[]want{{v1beta1.FindingIdlePool, v1beta1.ConfidenceHigh, "", toZero}}, ""},
		{"idle outranks the floor and the accelerator", func(o *PoolObservation) {
			o.Requests, o.PeakConcurrent, o.GPUMemPeak = Known(0), Known(1), Known(0.2)
		}, []want{idle}, ""},
		{"requests given up before they finished are no idleness", func(o *PoolObservation) {
			o.Requests, o.PromptTokens, o.OutputTokens = Known(0), Known(300), Known(13)
		}, nil, ""},
		{"idle by an idle GPU", func(o *PoolObservation) { o.Requests, o.GPUUtil = Sample{}, Known(0.01) },
			[]want{{v1beta1.FindingIdlePool, v1beta1.ConfidenceMedium, "730", toZero}}, ""},
		{"idle by a shared idle GPU", func(o *PoolObservation) { o.Requests, o.GPUUtil, o.GPUShared = Sample{}, Known(0.01), true },
			[]want{{v1beta1.FindingIdlePool, v1beta1.ConfidenceLow, "730", toZero}}, ""},
		{"an idle GPU does not outweigh known requests", func(o *PoolObservation) { o.GPUUtil = Known(0.01) }, nil, ""},
		{"a GPU at exactly 5%", func(o *PoolObservation) { o.Requests, o.GPUUtil = Sample{}, Known(0.05) }, nil, ""},
		{"already at zero", func(o *PoolObservation) { o.Requests, o.Replicas = Known(0), 0 }, nil, ""},

		{"floor above the peak", func(o *PoolObservation) { o.PeakConcurrent = Known(4) }, []want{floor}, ""},
		{"floor never below one", func(o *PoolObservation) { o.PeakConcurrent = Known(0) }, []want{floor}, ""},
		{"floor above the replicas running saves no more than the pool costs", func(o *PoolObservation) {
			o.PeakConcurrent, o.MinReplicas, o.Replicas = Known(4), 4, 1
		}, []want{{v1beta1.FindingOverProvisionedReplicas, v1beta1.ConfidenceHigh, "730", `{"spec":{"autoscaling":{"minReplicas":1}}}`}}, ""},
		{"peak just over one replica", func(o *PoolObservation) { o.PeakConcurrent = Known(5) }, nil, ""},
		{"peak unknown", func(o *PoolObservation) { o.PeakConcurrent = Sample{} }, nil, ""},
		{"no queue-depth target", func(o *PoolObservation) { o.PeakConcurrent, o.TargetQueueDepth = Known(1), 0 }, nil, ""},

		{"saturated at its ceiling", func(o *PoolObservation) { o.WaitingFraction, o.Replicas = Known(0.3), 4 },
			[]want{{v1beta1.FindingUnderProvisioned, v1beta1.ConfidenceHigh, "", `{"spec":{"autoscaling":{"maxReplicas":5}}}`}}, ""},
		{"waiting at exactly 10%", func(o *PoolObservation) { o.WaitingFraction, o.Replicas = Known(0.1), 4 }, nil, ""},
		{"waiting below its ceiling", func(o *PoolObservation) { o.WaitingFraction = Known(0.3) }, nil, ""},
		{"waiting unknown", func(o *PoolObservation) { o.WaitingFraction, o.Replicas = Sample{}, 4 }, nil, ""},
		{"no ceiling set", func(o *PoolObservation) { o.WaitingFraction, o.MaxReplicas = Known(0.3), 0 }, nil, ""},

		{"GPU memory mostly free", func(o *PoolObservation) { o.GPUMemPeak = Known(0.45) }, []want{accel}, ""},
		{"GPU memory mostly free, only MIG to share it", func(o *PoolObservation) { o.GPUMemPeak, o.Sharing = Known(0.2), "mig" },
			[]want{{v1beta1.FindingOversizedAccelerator, v1beta1.ConfidenceMedium, "", ""}}, ""},
		{"GPU memory mostly free, already shared", func(o *PoolObservation) { o.GPUMemPeak, o.GPUShared = Known(0.2), true }, nil, ""},
		{"GPU memory used", func(o *PoolObservation) { o.GPUMemPeak = Known(0.46) }, nil, ""},
		{"GPU memory unknown", func(o *PoolObservation) { o.GPUMemPeak = Sample{} }, nil, ""},

		// A million tokens an hour in and as many out: $1 here, $0.50 at the named model's prices.
		{"costlier than the model it is compared with", func(o *PoolObservation) { compare(o, 0.1, 0.4) },
			[]want{{v1beta1.FindingCostlierThanExternal, v1beta1.ConfidenceMedium, "370", ""}}, ""},
		{"as costly as the model it is compared with", func(o *PoolObservation) { compare(o, 0.3, 0.5) }, nil, ""},
		{"compared with a model of unknown price", func(o *PoolObservation) { compare(o, 0.1, 0.4); o.External.Output = Sample{} }, nil, ""},
		{"compared at an unknown cost", func(o *PoolObservation) { compare(o, 0.1, 0.4); o.PoolCost = Sample{} }, nil, ""},
		{"compared with its tokens unknown", func(o *PoolObservation) { compare(o, 0.1, 0.4); o.PromptTokens = Sample{} }, nil, ""},
		{"idle outranks the comparison", func(o *PoolObservation) {
			compare(o, 0.1, 0.4)
			o.Requests, o.PromptTokens, o.OutputTokens = Known(0), Known(0), Known(0)
		}, []want{idle}, ""},
		{"compared within the sizing window", func(o *PoolObservation) { compare(o, 0.1, 0.4); o.ReadyFor = 2 * day },
			[]want{{v1beta1.FindingCostlierThanExternal, v1beta1.ConfidenceMedium, "370", ""}}, ""},

		{"ready for less than the idle window", func(o *PoolObservation) { o.Requests, o.ReadyFor = Known(0), 23*time.Hour }, nil, v1beta1.ReasonWindowNotElapsed},
		{"ready for less than the sizing window", func(o *PoolObservation) {
			o.PeakConcurrent, o.GPUMemPeak, o.ReadyFor = Known(1), Known(0.2), 2*day
		}, nil, ""},
		{"idle within the sizing window", func(o *PoolObservation) { o.Requests, o.ReadyFor = Known(0), 2*day }, []want{idle}, ""},
		{"no signal on a CPU pool", func(o *PoolObservation) { o.Requests, o.GPUs = Sample{}, 0 }, nil, v1beta1.ReasonNoTrafficSignal},
		{"no signal on a GPU pool", func(o *PoolObservation) { o.Requests, o.GPUUtil = Sample{}, Sample{} }, nil, v1beta1.ReasonNoTrafficSignal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := PoolFindings(busy(tc.change), windows)
			check(t, got, tc.wants)
			if reason != tc.reason {
				t.Errorf("reason = %q, want %q", reason, tc.reason)
			}
		})
	}
}

func TestUnderProvisionedSaysItCostsMore(t *testing.T) {
	got, _ := PoolFindings(PoolObservation{ReadyFor: 8 * day, Replicas: 1, MinReplicas: 1, MaxReplicas: 1,
		Requests: Known(9), WaitingFraction: Known(0.5)}, windows)
	if len(got) != 1 || !slices.Contains(got[0].Evidence, v1beta1.EfficiencyEvidence{Name: "costIncrease", Value: "true"}) {
		t.Errorf("got %+v, want one finding marked costIncrease", got)
	}
}

func TestCostPerMillionTokens(t *testing.T) {
	for _, tc := range []struct {
		name string
		o    PoolObservation
		want string
	}{
		{"a dollar an hour for two million tokens", PoolObservation{PoolCost: Known(1), PromptTokens: Known(24e6), OutputTokens: Known(24e6)}, "500m"},
		{"two significant digits", PoolObservation{PoolCost: Known(1), PromptTokens: Known(1e6), OutputTokens: Known(6e6)}, "3400m"},
		{"far below a cent", PoolObservation{PoolCost: Known(0.001), PromptTokens: Known(24e6), OutputTokens: Known(24e6)}, "500u"},
		{"no tokens", PoolObservation{PoolCost: Known(1), PromptTokens: Known(0), OutputTokens: Known(0)}, ""},
		{"tokens unknown", PoolObservation{PoolCost: Known(1), PromptTokens: Known(24e6)}, ""},
		{"cost unknown", PoolObservation{PromptTokens: Known(24e6), OutputTokens: Known(24e6)}, ""},
	} {
		got := ""
		if q := CostPerMillionTokens(tc.o, windows); q != nil {
			got = q.String()
		}
		if got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
