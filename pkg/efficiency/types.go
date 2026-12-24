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

// Package efficiency decides, from what was measured about a pool, agent, service, accelerator,
// RuntimeClass or member cluster, how it could be sized or run better. It does no I/O.
package efficiency

import (
	"fmt"
	"math"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

// Sample is a measured value, or the fact that nothing was measured.
type Sample struct {
	Value float64
	Known bool
}

// Known is a measured value. NaN and infinity, which Prometheus answers for a division by zero, are
// not measurements.
func Known(v float64) Sample {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return Sample{}
	}
	return Sample{Value: v, Known: true}
}

// Windows is how much history the rules judge on.
type Windows struct {
	Idle     time.Duration // how long something must be idle, 24h by default
	Sizing   time.Duration // how long usage must be seen before it is resized, 168h by default
	Headroom float64       // what a recommended size adds to the observed peak, 1.2 by default
}

// Cost is USD per hour, averaged over Windows.Idle.
type Cost struct {
	CPU, RAM, GPU, Total Sample
}

// PoolObservation is what was measured about a model pool.
type PoolObservation struct {
	Backend          string // RayService, Standalone, AIBrix or NIM
	CanScaleToZero   bool   // a RayService, or a Standalone pool behind the KEDA HTTP add-on
	ReadyFor         time.Duration
	Replicas         int32
	MinReplicas      int32
	MaxReplicas      int32
	TargetQueueDepth int32
	Requests         Sample // completed over Windows.Idle
	PeakConcurrent   Sample // max running+waiting, pool-wide, over Windows.Sizing
	WaitingFraction  Sample // share of samples with waiting > 0, over Windows.Sizing
	GPUs             int32  // whole GPUs held; 0 on CPU
	GPUShared        bool   // spec.hardware.fractional is not none
	GPUUtil          Sample // 0..1, average over Windows.Idle
	GPUMemPeak       Sample // peak used / card memory, over Windows.Sizing
	PromptTokens     Sample // read over Windows.Idle
	OutputTokens     Sample // written over Windows.Idle
	PoolCost         Sample // USD per hour of all its pods; Cost leaves out what stays when it scales to zero
	External         ExternalPrice
	Sharing          string // the hardware.fractional value this cluster can serve for the pool's class (timeslice, mps, kai, mig), or empty
	Cost             Cost
}

// ExternalPrice is what the model that a pool's owner compares it with costs, in USD per token.
type ExternalPrice struct {
	Model         string
	Input, Output Sample
}

// AgentObservation is what was measured about an agent's sandboxes.
type AgentObservation struct {
	ReadyFor   time.Duration
	TTLSeconds int32
	// RestartsOnIdle is set when a new sandbox replaces the one the timeout ends, whether or not
	// anyone calls: a shorter timeout then saves nothing.
	RestartsOnIdle bool
	WarmReplicas   int32
	RunningHours   Sample             // sandbox_seconds, over Windows.Sizing
	ActiveHours    Sample             // 5-minute buckets with metered activity, over Windows.Sizing
	SessionsSeen   Sample             // live sessions plus sessions with metered activity in Windows.Sizing
	ClaimPeak      Sample             // most sandboxes claimed in any five minutes, over Windows.Sizing
	ColdShare      Sample             // share of the claims that found no warm sandbox, over Windows.Sizing
	Size           ServiceObservation // sized as a service's sandboxes are; no requests: not judged
	Cost           Cost
}

// ServiceObservation is what was measured about a long-running sandbox service.
type ServiceObservation struct {
	ReadyFor   time.Duration
	CPURequest resource.Quantity
	MemRequest resource.Quantity
	CPUP95     Sample // cores, over Windows.Sizing
	MemPeak    Sample // bytes, over Windows.Sizing
	Cost       Cost
}

// AcceleratorObservation is what was measured about one accelerator class of the cluster.
type AcceleratorObservation struct {
	Class       string
	Allocatable int64
	Requested   int64
	IdleFor     time.Duration // from the candidate's since
	Util        Sample
	IdleGPUCost Sample // USD per hour for the unallocated GPUs
}

// RuntimeClassObservation is what was measured about a RuntimeClass's sandboxes.
type RuntimeClassObservation struct {
	Name          string
	HasOverhead   bool
	Unaccounted   time.Duration
	MeasuredBytes Sample
}

// FleetClusterObservation is what is known about a member cluster's use.
type FleetClusterObservation struct {
	PlacedAgents int
	EmptyFor     time.Duration
}

// Monthly is an hourly cost over a 730-hour month, in USD: two significant digits from $10, whole
// cents below. The rounding also keeps noise from rewriting a report.
func Monthly(hourly float64) resource.Quantity {
	cents := math.Round(hourly * 730 * 100)
	if cents >= 1000 {
		step := math.Pow(10, math.Floor(math.Log10(cents))-1)
		cents = math.Round(cents/step) * step
	}
	return *resource.NewMilliQuantity(int64(cents)*10, resource.DecimalSI)
}

// Pct formats a share from 0 to 1 as a whole percent.
func Pct(v float64) string {
	return fmt.Sprintf("%.0f%%", v*100)
}

// Hours formats a duration as whole hours, rounded down.
func Hours(d time.Duration) string {
	return fmt.Sprintf("%dh", int64(d/time.Hour))
}
