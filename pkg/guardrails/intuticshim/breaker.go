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

package intuticshim

import (
	"sync"
	"time"
)

// BreakerAction mirrors GuardrailLoopBurnSpec.Action's enum (block;kill).
type BreakerAction string

const (
	BreakerActionBlock BreakerAction = "block"
	BreakerActionKill  BreakerAction = "kill"
)

// CircuitBreaker is guardian's independent, in-process loop/cost circuit — deliberately not
// backed by LiteLLM's own budget enforcement (verified live and real, M7) so a fast local
// signal exists even if LiteLLM's spend propagation lags or is unreachable. Tracks two
// thresholds: a per-minute call-rate window (reset every 60s) and a cumulative session
// budget (never reset — this guardian's whole process lifetime is one agent session).
//
// Once tripped in "kill" mode, the breaker latches: every subsequent Allow call is refused
// until the process restarts, matching the plan's "loop-burn KILL latch" scenario — a
// killed agent does not get better on its own next request.
type CircuitBreaker struct {
	maxCallsPerMin int32
	maxUSD         float64
	action         BreakerAction

	mu            sync.Mutex
	windowStart   time.Time
	callsInWindow int32
	spentUSD      float64
	killed        bool
}

// NewCircuitBreaker builds a breaker from a GuardrailLoopBurnSpec-shaped configuration. A
// zero maxCallsPerMin or maxUSD disables that specific threshold (not both — pass 0/0 for a
// breaker that never trips, used when GuardrailPolicy.spec.loopBurn is entirely unset).
func NewCircuitBreaker(maxCallsPerMin int32, maxUSD float64, action BreakerAction) *CircuitBreaker {
	if action == "" {
		action = BreakerActionKill
	}
	return &CircuitBreaker{maxCallsPerMin: maxCallsPerMin, maxUSD: maxUSD, action: action, windowStart: time.Now()}
}

// Allow reports whether the next call may proceed. Call once per inbound request, before
// forwarding it upstream.
func (b *CircuitBreaker) Allow(now time.Time) (bool, string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.killed {
		return false, "circuit breaker latched: session killed"
	}
	if b.maxUSD > 0 && b.spentUSD >= b.maxUSD {
		return b.tripLocked("session budget exceeded")
	}
	if b.maxCallsPerMin <= 0 {
		return true, ""
	}

	if now.Sub(b.windowStart) >= time.Minute {
		b.windowStart = now
		b.callsInWindow = 0
	}
	if b.callsInWindow >= b.maxCallsPerMin {
		return b.tripLocked("call rate exceeded")
	}
	b.callsInWindow++
	return true, ""
}

// RecordSpend adds cost (from EstimateCostUSD) to the running session total, tripping the
// breaker immediately if it crosses maxUSD — called after a response is observed, so a
// single expensive call can trip the breaker before Allow would have caught it on the next
// request.
func (b *CircuitBreaker) RecordSpend(cost float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.spentUSD += cost
	if b.maxUSD > 0 && b.spentUSD >= b.maxUSD {
		_, _ = b.tripLocked("session budget exceeded")
	}
}

// tripLocked marks the breaker tripped when action is "kill" (a permanent latch) and
// always returns Allow=false — "block" mode refuses this one call but does not latch,
// letting a later call succeed if calls-in-window/spend later reads as under threshold
// again (e.g. after the per-minute window rolls over).
func (b *CircuitBreaker) tripLocked(reason string) (bool, string) {
	if b.action == BreakerActionKill {
		b.killed = true
	}
	return false, reason
}

// Killed reports whether the breaker has latched into KILL.
func (b *CircuitBreaker) Killed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.killed
}
