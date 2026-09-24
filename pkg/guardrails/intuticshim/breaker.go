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
	"strconv"
	"sync"
	"time"
)

// BreakerAction mirrors GuardrailLoopBurnSpec.Action's enum (block;kill;approve). Also
// reused for GuardrailCircuitBreakerSpec.Action, whose CRD enum is narrower (block;kill
// only — approve is deliberately excluded there, see that spec's doc) — the CRD's own
// enum validation is what enforces that narrower domain; this shared Go type only carries
// the string through MapPolicy.
type BreakerAction string

const (
	BreakerActionBlock   BreakerAction = "block"
	BreakerActionKill    BreakerAction = "kill"
	BreakerActionApprove BreakerAction = "approve"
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
	maxCallsPerMin     int32
	maxUSD             float64
	maxCallsPerSession int32
	action             BreakerAction

	mu            sync.Mutex
	windowStart   time.Time
	callsInWindow int32
	spentUSD      float64
	killed        bool
	// sessionCalls counts calls per x-agentidp-session for MaxCallsPerSession. Sessions are
	// short-lived (their sandboxes end on an idle TTL) and few per agent, so the map is
	// bounded in practice; a session over its cap trips the breaker's action.
	sessionCalls map[string]int32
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
// SetSessionCap sets MaxCallsPerSession (Config.LoopBurn.MaxCallsPerSession); zero disables.
func (b *CircuitBreaker) SetSessionCap(n int32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.maxCallsPerSession = n
}

// AllowSession counts one call for session and reports whether it is still within the
// per-session cap. A call with no session is not counted (see Config.LoopBurn.MaxCallsPerSession).
func (b *CircuitBreaker) AllowSession(session string) (bool, string) {
	if session == "" {
		return true, ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.killed {
		return false, "circuit breaker latched: session killed"
	}
	if b.maxCallsPerSession <= 0 {
		return true, ""
	}
	if b.sessionCalls == nil {
		b.sessionCalls = map[string]int32{}
	}
	if b.sessionCalls[session] >= b.maxCallsPerSession {
		return b.tripLocked("session call cap exceeded (" + strconv.Itoa(int(b.maxCallsPerSession)) + " calls)")
	}
	b.sessionCalls[session]++
	return true, ""
}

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

// errorRateMinSamples is the hardcoded floor below which ErrorRateBreaker never trips,
// regardless of errorRatePercent — a single failing call out of one observed call is a
// 100% error rate but tells you nothing about the aggregate; the plan calls this out
// explicitly ("one failing call of one must not trip").
const errorRateMinSamples = 10

// ErrorRateBreaker is guardian's aggregate error-rate circuit — deliberately a separate
// mechanism from CircuitBreaker above, not an extension of it: CircuitBreaker trips on
// call-RATE or cumulative SPEND (how much/how often), independent of whether those calls
// succeeded; ErrorRateBreaker trips on the PROPORTION of calls that errored within a
// rolling window, independent of volume or cost. Configured from
// GuardrailCircuitBreakerSpec via Config.CircuitBreaker (see config.go).
//
// Block-mode trips gain cooldownUntil hysteresis (unlike CircuitBreaker's block mode,
// which simply re-evaluates the current window/budget on the next call): an error-rate
// trip means the recent past was unhealthy, so re-probing on literally the next call would
// almost certainly trip again on the same bad window. cooldownUntil instead withholds
// traffic for a fixed duration before allowing a probe — by then RecordResult's window
// rollover has naturally reset the error tally, so the "probe" is a fresh window, not an
// instant re-trip. Kill mode latches permanently, same as CircuitBreaker.
type ErrorRateBreaker struct {
	errorRatePercent int32 // 0 disables the breaker entirely
	windowSeconds    int32
	cooldownSeconds  int32
	action           BreakerAction

	mu            sync.Mutex
	windowStart   time.Time
	total         int32
	errors        int32
	killed        bool
	cooldownUntil time.Time
}

// NewErrorRateBreaker builds a breaker from a GuardrailCircuitBreakerSpec-shaped
// configuration. windowSeconds/cooldownSeconds default to 60/300 when zero, matching the
// CRD's own kubebuilder defaults — this constructor also has to handle the zero-value
// Config produced when GuardrailPolicy.spec.circuitBreaker is entirely unset, which never
// reaches the API server's defaulting webhook.
func NewErrorRateBreaker(errorRatePercent, windowSeconds, cooldownSeconds int32, action BreakerAction) *ErrorRateBreaker {
	if windowSeconds <= 0 {
		windowSeconds = 60
	}
	if cooldownSeconds <= 0 {
		cooldownSeconds = 300
	}
	if action == "" {
		action = BreakerActionBlock
	}
	return &ErrorRateBreaker{
		errorRatePercent: errorRatePercent,
		windowSeconds:    windowSeconds,
		cooldownSeconds:  cooldownSeconds,
		action:           action,
		windowStart:      time.Now(),
	}
}

// Allow reports whether the next call may proceed. Call once per inbound request, before
// forwarding it upstream — mirrors CircuitBreaker.Allow's call contract so both breakers
// gate the same request in the same way from the proxy's perspective.
func (b *ErrorRateBreaker) Allow(now time.Time) (bool, string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.killed {
		return false, "error-rate circuit breaker latched: session killed"
	}
	if now.Before(b.cooldownUntil) {
		return false, "error-rate circuit breaker cooling down"
	}
	return true, ""
}

// RecordResult records one completed call's outcome and trips the breaker if the rolling
// window's error rate has reached errorRatePercent with at least errorRateMinSamples
// observed. Call after each response is observed (success or error), mirroring
// CircuitBreaker.RecordSpend's call contract.
func (b *ErrorRateBreaker) RecordResult(isError bool, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.killed {
		return
	}
	if now.Sub(b.windowStart) >= time.Duration(b.windowSeconds)*time.Second {
		b.windowStart = now
		b.total = 0
		b.errors = 0
	}

	b.total++
	if isError {
		b.errors++
	}

	if b.errorRatePercent <= 0 || b.total < errorRateMinSamples {
		return
	}
	rate := float64(b.errors) / float64(b.total) * 100
	if rate >= float64(b.errorRatePercent) {
		b.tripLocked(now)
	}
}

// tripLocked marks the breaker tripped: kill mode latches permanently (Killed() then
// reports true forever); block mode sets cooldownUntil so Allow refuses traffic for
// cooldownSeconds, after which the naturally-reset window (see RecordResult) lets a fresh
// probe through instead of instantly re-tripping on stale counts.
func (b *ErrorRateBreaker) tripLocked(now time.Time) {
	if b.action == BreakerActionKill {
		b.killed = true
		return
	}
	b.cooldownUntil = now.Add(time.Duration(b.cooldownSeconds) * time.Second)
}

// Killed reports whether the breaker has latched into KILL.
func (b *ErrorRateBreaker) Killed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.killed
}
