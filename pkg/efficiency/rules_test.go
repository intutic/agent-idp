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
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/intutic/agent-idp/api/v1beta1"
)

func TestAgentFindings(t *testing.T) {
	// An agent busy half the time its sandboxes run, at $1 an hour: no findings.
	busy := func(change func(*AgentObservation)) AgentObservation {
		o := AgentObservation{ReadyFor: 8 * day, TTLSeconds: 1800, RunningHours: Known(100), ActiveHours: Known(50),
			SessionsSeen: Known(3), Cost: Cost{Total: Known(1)}}
		change(&o)
		return o
	}
	const ttl = `{"spec":{"sandbox":{"ttlSeconds":900}}}`
	const suspend = `{"spec":{"sandbox":{"hibernation":"Suspend","ttlSeconds":900}}}`
	warm := want{v1beta1.FindingIdleWarmPool, v1beta1.ConfidenceMedium, "", `{"spec":{"sandbox":{"warmReplicas":0}}}`}
	size := func(request string, used float64) ServiceObservation {
		return ServiceObservation{ReadyFor: 8 * day, CPURequest: resource.MustParse(request), CPUP95: Known(used)}
	}

	for _, tc := range []struct {
		name   string
		change func(*AgentObservation)
		wants  []want
		reason string
	}{
		{"busy", func(*AgentObservation) {}, nil, ""},
		// 80% idle, half of it saved by halving the timeout: 0.8 × 0.5 × $730.
		{"mostly idle", func(o *AgentObservation) { o.ActiveHours = Known(20) }, []want{{v1beta1.FindingIdleSandboxTime, v1beta1.ConfidenceHigh, "290", ttl}}, ""},
		{"mostly idle at an unknown cost", func(o *AgentObservation) { o.ActiveHours, o.Cost = Known(20), Cost{} },
			[]want{{v1beta1.FindingIdleSandboxTime, v1beta1.ConfidenceHigh, "", ttl}}, ""},
		{"exactly 70% idle", func(o *AgentObservation) { o.ActiveHours = Known(30) },
			[]want{{v1beta1.FindingIdleSandboxTime, v1beta1.ConfidenceHigh, "260", ttl}}, ""},
		{"never active", func(o *AgentObservation) { o.ActiveHours = Known(0) }, []want{{v1beta1.FindingIdleSandboxTime, v1beta1.ConfidenceHigh, "370", ttl}}, ""},
		{"less than 70% idle", func(o *AgentObservation) { o.ActiveHours = Known(31) }, nil, ""},
		{"active while nothing ran", func(o *AgentObservation) { o.ActiveHours = Known(120) }, nil, ""},
		{"timeout already 900", func(o *AgentObservation) { o.ActiveHours, o.TTLSeconds = Known(0), 900 }, nil, ""},
		{"ran for exactly a seventh of the window", func(o *AgentObservation) { o.RunningHours, o.ActiveHours = Known(24), Known(0) },
			[]want{{v1beta1.FindingIdleSandboxTime, v1beta1.ConfidenceHigh, "370", ttl}}, ""},
		{"ran too little to judge", func(o *AgentObservation) { o.RunningHours, o.ActiveHours = Known(23), Known(0) }, nil, ""},
		{"never ran", func(o *AgentObservation) { o.RunningHours, o.ActiveHours = Known(0), Known(0) }, nil, ""},
		{"running time unknown", func(o *AgentObservation) { o.RunningHours = Sample{} }, nil, v1beta1.ReasonNoUtilizationSource},
		{"activity unknown", func(o *AgentObservation) { o.ActiveHours = Sample{} }, nil, v1beta1.ReasonNoUtilizationSource},
		{"ready for less than the sizing window", func(o *AgentObservation) { o.ActiveHours, o.ReadyFor = Known(0), 6*day }, nil, v1beta1.ReasonWindowNotElapsed},

		// Delete mode: the operator replaces the sandbox at the timeout, so only suspending it saves. 5%
		// active, and each active five minutes keeps it up for at most 15 more: 1 − 4 × 0.05 of $730.
		{"idle, and restarted by the timeout", func(o *AgentObservation) { o.ActiveHours, o.RestartsOnIdle = Known(5), true },
			[]want{{v1beta1.FindingIdleSandboxTime, v1beta1.ConfidenceHigh, "580", suspend}}, ""},
		{"idle, restarted by a timeout of ten minutes", func(o *AgentObservation) { o.ActiveHours, o.RestartsOnIdle, o.TTLSeconds = Known(5), true, 600 },
			[]want{{v1beta1.FindingIdleSandboxTime, v1beta1.ConfidenceHigh, "620", `{"spec":{"sandbox":{"hibernation":"Suspend","ttlSeconds":600}}}`}}, ""},
		{"restarted, with too much activity to promise a saving", func(o *AgentObservation) { o.ActiveHours, o.RestartsOnIdle = Known(30), true },
			[]want{{v1beta1.FindingIdleSandboxTime, v1beta1.ConfidenceHigh, "", suspend}}, ""},
		{"restarted, but busy", func(o *AgentObservation) { o.RestartsOnIdle = true }, nil, ""},

		{"warm pool nobody used", func(o *AgentObservation) { o.WarmReplicas, o.SessionsSeen = 2, Known(0) }, []want{warm}, ""},
		{"warm pool used", func(o *AgentObservation) { o.WarmReplicas = 2 }, nil, ""},
		{"no warm pool", func(o *AgentObservation) { o.SessionsSeen = Known(0) }, nil, ""},
		{"warm pool, sessions unknown", func(o *AgentObservation) { o.WarmReplicas, o.SessionsSeen = 2, Sample{} }, nil, ""},

		// The most sandboxes claimed in any five minutes is what a warm pool has to hold.
		{"warm pool larger than any burst", func(o *AgentObservation) { o.WarmReplicas, o.ClaimPeak = 5, Known(1.25) },
			[]want{{v1beta1.FindingOversizedWarmPool, v1beta1.ConfidenceMedium, "", `{"spec":{"sandbox":{"warmReplicas":2}}}`}}, ""},
		{"warm pool the size of a burst", func(o *AgentObservation) { o.WarmReplicas, o.ClaimPeak, o.ColdShare = 5, Known(5), Known(0.1) }, nil, ""},
		{"warm pool that runs out", func(o *AgentObservation) { o.WarmReplicas, o.ClaimPeak, o.ColdShare = 4, Known(6), Known(0.3) },
			[]want{{v1beta1.FindingUndersizedWarmPool, v1beta1.ConfidenceMedium, "", `{"spec":{"sandbox":{"warmReplicas":6}}}`}}, ""},
		{"warm pool that runs out far below the burst is at most doubled",
			func(o *AgentObservation) { o.WarmReplicas, o.ClaimPeak, o.ColdShare = 4, Known(60), Known(0.9) },
			[]want{{v1beta1.FindingUndersizedWarmPool, v1beta1.ConfidenceMedium, "", `{"spec":{"sandbox":{"warmReplicas":8}}}`}}, ""},
		{"warm pool that runs out though no burst is larger", func(o *AgentObservation) { o.WarmReplicas, o.ClaimPeak, o.ColdShare = 4, Known(2), Known(0.3) },
			[]want{{v1beta1.FindingUndersizedWarmPool, v1beta1.ConfidenceMedium, "", `{"spec":{"sandbox":{"warmReplicas":5}}}`}}, ""},
		{"cold starts without a warm pool", func(o *AgentObservation) { o.ClaimPeak, o.ColdShare = Known(6), Known(1) }, nil, ""},
		{"warm pool, claims unknown", func(o *AgentObservation) { o.WarmReplicas, o.ColdShare = 5, Known(0.3) }, nil, ""},
		{"warm pool, cold starts unknown", func(o *AgentObservation) { o.WarmReplicas, o.ClaimPeak = 5, Known(9) }, nil, ""},
		{"warm pool nobody used is idle, not large",
			func(o *AgentObservation) { o.WarmReplicas, o.SessionsSeen, o.ClaimPeak = 2, Known(0), Known(0) }, []want{warm}, ""},

		{"requests larger than the need", func(o *AgentObservation) { o.Size = size("1", 0.25) },
			[]want{{v1beta1.FindingOversizedRequests, v1beta1.ConfidenceHigh, "", `{"spec":{"sandbox":{"resources":{"requests":{"cpu":"300m"}}}}}`}}, ""},
		{"requests smaller than the need", func(o *AgentObservation) { o.Size = size("100m", 0.25) },
			[]want{{v1beta1.FindingUndersizedRequests, v1beta1.ConfidenceHigh, "", `{"spec":{"sandbox":{"resources":{"requests":{"cpu":"300m"}}}}}`}}, ""},
		{"requests that fit", func(o *AgentObservation) { o.Size = size("300m", 0.25) }, nil, ""},
		{"requests nothing was measured for", func(o *AgentObservation) { o.Size = size("1", 0); o.Size.CPUP95 = Sample{} }, nil, v1beta1.ReasonNoUtilizationSource},
		{"requests whose use was not seen for long enough",
			func(o *AgentObservation) { o.Size = size("1", 0.25); o.Size.ReadyFor = 6 * day }, nil, v1beta1.ReasonWindowNotElapsed},
		{"no requests to judge", func(o *AgentObservation) { o.Size.CPUP95 = Known(0.25) }, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := AgentFindings(busy(tc.change), windows)
			check(t, got, tc.wants)
			if reason != tc.reason {
				t.Errorf("reason = %q, want %q", reason, tc.reason)
			}
		})
	}
}

func TestServiceFindings(t *testing.T) {
	const mi = 1 << 20
	// A service that requests 1 CPU and 1Gi and needs, with headroom, 0.96 CPU and 960Mi: no findings.
	fit := func(change func(*ServiceObservation)) ServiceObservation {
		o := ServiceObservation{ReadyFor: 8 * day, CPURequest: resource.MustParse("1"), MemRequest: resource.MustParse("1Gi"),
			CPUP95: Known(0.8), MemPeak: Known(800 * mi), Cost: Cost{CPU: Known(0.05), RAM: Known(0.01)}}
		change(&o)
		return o
	}
	requests := func(r string) string { return `{"spec":{"resources":{"requests":{` + r + `}}}}` }
	over := func(savings, r string) want {
		return want{v1beta1.FindingOversizedRequests, v1beta1.ConfidenceHigh, savings, requests(r)}
	}
	under := func(r string) want {
		return want{v1beta1.FindingUndersizedRequests, v1beta1.ConfidenceHigh, "", requests(r)}
	}

	for _, tc := range []struct {
		name   string
		change func(*ServiceObservation)
		wants  []want
		reason string
	}{
		{"fits", func(*ServiceObservation) {}, nil, ""},
		// 0.25 × 1.2 is 0.30000000000000004 cores in floating point: still 300m, not 350m.
		{"CPU oversized", func(o *ServiceObservation) { o.CPUP95 = Known(0.25) }, []want{over("26", `"cpu":"300m"`)}, ""},
		{"memory oversized", func(o *ServiceObservation) { o.MemPeak = Known(200 * mi) }, []want{over("5480m", `"memory":"256Mi"`)}, ""},
		{"both oversized", func(o *ServiceObservation) { o.CPUP95, o.MemPeak = Known(0.25), Known(200*mi) }, []want{over("31", `"cpu":"300m","memory":"256Mi"`)}, ""},
		{"both oversized, one price unknown", func(o *ServiceObservation) {
			o.CPUP95, o.MemPeak, o.Cost.RAM = Known(0.25), Known(200*mi), Sample{}
		}, []want{over("26", `"cpu":"300m","memory":"256Mi"`)}, ""},
		{"oversized at an unknown cost", func(o *ServiceObservation) { o.CPUP95, o.Cost = Known(0.25), Cost{} }, []want{over("", `"cpu":"300m"`)}, ""},
		{"CPU undersized", func(o *ServiceObservation) { o.CPUP95 = Known(2) }, []want{under(`"cpu":"2400m"`)}, ""},
		{"memory undersized", func(o *ServiceObservation) { o.MemPeak = Known(1200 * mi) }, []want{under(`"memory":"1472Mi"`)}, ""},
		{"CPU oversized while memory is undersized", func(o *ServiceObservation) { o.CPUP95, o.MemPeak = Known(0.25), Known(1200*mi) },
			[]want{over("26", `"cpu":"300m"`), under(`"memory":"1472Mi"`)}, ""},
		{"an idle CPU rounds up to the smallest step", func(o *ServiceObservation) { o.CPUP95 = Known(0) }, []want{over("35", `"cpu":"50m"`)}, ""},
		{"a request already at the smallest step", func(o *ServiceObservation) { o.CPURequest, o.CPUP95 = resource.MustParse("10m"), Known(0.001) }, nil, ""},
		{"CPU has no request", func(o *ServiceObservation) { o.CPURequest, o.CPUP95 = resource.Quantity{}, Known(0.25) }, nil, ""},
		{"CPU unknown", func(o *ServiceObservation) { o.CPUP95 = Sample{} }, nil, ""},
		// A running container cannot peak at no memory: gVisor's per-container series read 0.
		{"a memory peak of nothing was not measured", func(o *ServiceObservation) { o.MemPeak = Known(0) }, nil, ""},
		{"no usage", func(o *ServiceObservation) { o.CPUP95, o.MemPeak = Sample{}, Sample{} }, nil, v1beta1.ReasonNoUtilizationSource},
		{"no usage but a memory peak of nothing", func(o *ServiceObservation) { o.CPUP95, o.MemPeak = Sample{}, Known(0) }, nil, v1beta1.ReasonNoUtilizationSource},
		{"ready for less than the sizing window", func(o *ServiceObservation) { o.CPUP95, o.ReadyFor = Known(0.1), 6*day }, nil, v1beta1.ReasonWindowNotElapsed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := ServiceFindings(fit(tc.change), windows)
			check(t, got, tc.wants)
			if reason != tc.reason {
				t.Errorf("reason = %q, want %q", reason, tc.reason)
			}
		})
	}

	t.Run("headroom of one", func(t *testing.T) {
		got, _ := ServiceFindings(fit(func(o *ServiceObservation) { o.CPUP95 = Known(0.25) }), Windows{Idle: day, Sizing: 7 * day, Headroom: 1})
		check(t, got, []want{over("27", `"cpu":"250m"`)})
	})
}

func TestAcceleratorFindings(t *testing.T) {
	spare := want{v1beta1.FindingIdleAcceleratorCapacity, v1beta1.ConfidenceHigh, "730", ""}
	unpriced := spare
	unpriced.savings = ""
	for _, tc := range []struct {
		name  string
		o     AcceleratorObservation
		wants []want
	}{
		{"spare", AcceleratorObservation{Class: "nvidia-l4", Allocatable: 4, Requested: 3, IdleFor: day, IdleGPUCost: Known(1)}, []want{spare}},
		{"spare at an unknown cost", AcceleratorObservation{Class: "nvidia-l4", Allocatable: 4, IdleFor: day}, []want{unpriced}},
		{"all requested", AcceleratorObservation{Class: "nvidia-l4", Allocatable: 4, Requested: 4, IdleFor: day}, nil},
		{"spare for less than the idle window", AcceleratorObservation{Class: "nvidia-l4", Allocatable: 4, IdleFor: day - time.Second}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) { check(t, AcceleratorFindings(tc.o, windows), tc.wants) })
	}
}

func TestRuntimeClassFindings(t *testing.T) {
	missing := []want{{v1beta1.FindingMissingRuntimeOverhead, v1beta1.ConfidenceHigh, "", ""}}
	for _, tc := range []struct {
		name  string
		o     RuntimeClassObservation
		wants []want
	}{
		{"no overhead", RuntimeClassObservation{Name: "gvisor", Unaccounted: day}, missing},
		{"no overhead, measured", RuntimeClassObservation{Name: "gvisor", Unaccounted: day, MeasuredBytes: Known(29 << 20)}, missing},
		{"overhead set", RuntimeClassObservation{Name: "gvisor", HasOverhead: true, Unaccounted: day}, nil},
		{"for less than the idle window", RuntimeClassObservation{Name: "gvisor", Unaccounted: time.Hour}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RuntimeClassFindings(tc.o, windows)
			check(t, got, tc.wants)
			if len(got) == 1 && strings.Contains(got[0].Summary, "29Mi") != tc.o.MeasuredBytes.Known {
				t.Errorf("summary %q, measured %+v", got[0].Summary, tc.o.MeasuredBytes)
			}
		})
	}
}

func TestFleetClusterFindings(t *testing.T) {
	for _, tc := range []struct {
		name  string
		o     FleetClusterObservation
		wants []want
	}{
		{"empty", FleetClusterObservation{EmptyFor: 7 * day}, []want{{v1beta1.FindingIdleCluster, v1beta1.ConfidenceHigh, "", ""}}},
		{"used", FleetClusterObservation{PlacedAgents: 1, EmptyFor: 7 * day}, nil},
		{"empty for less than the sizing window", FleetClusterObservation{EmptyFor: day}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) { check(t, FleetClusterFindings(tc.o, windows), tc.wants) })
	}
}
