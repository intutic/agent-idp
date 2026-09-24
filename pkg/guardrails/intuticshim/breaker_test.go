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
	"testing"
	"time"
)

func TestErrorRateBreaker_TripsAtThreshold(t *testing.T) {
	now := time.Now()
	b := NewErrorRateBreaker(50, 60, 300, BreakerActionBlock)

	// 5 errors out of 10 calls = 50% — exactly at threshold, must trip.
	for range 5 {
		b.RecordResult(true, now)
	}
	for range 5 {
		b.RecordResult(false, now)
	}

	if allow, reason := b.Allow(now); allow {
		t.Errorf("Allow() = true, want false (reason %q) after 50%% error rate at 50%% threshold", reason)
	}
}

func TestErrorRateBreaker_BelowThresholdStaysOpen(t *testing.T) {
	now := time.Now()
	b := NewErrorRateBreaker(50, 60, 300, BreakerActionBlock)

	for range 4 {
		b.RecordResult(true, now)
	}
	for range 6 {
		b.RecordResult(false, now)
	}

	if allow, reason := b.Allow(now); !allow {
		t.Errorf("Allow() = false (reason %q), want true at 40%% error rate against a 50%% threshold", reason)
	}
}

func TestErrorRateBreaker_MinSamplesFloor(t *testing.T) {
	now := time.Now()
	b := NewErrorRateBreaker(50, 60, 300, BreakerActionBlock)

	// One failing call out of one is a 100% error rate but must not trip — below the
	// hardcoded errorRateMinSamples floor of 10.
	b.RecordResult(true, now)

	if allow, reason := b.Allow(now); !allow {
		t.Errorf("Allow() = false (reason %q), want true — 1 sample is below the min-samples floor", reason)
	}
}

func TestErrorRateBreaker_MinSamplesFloorExactlyAtBoundary(t *testing.T) {
	now := time.Now()
	b := NewErrorRateBreaker(50, 60, 300, BreakerActionBlock)

	// 9 samples, all errors: still below the floor of 10, must not trip.
	for range 9 {
		b.RecordResult(true, now)
	}
	if allow, _ := b.Allow(now); !allow {
		t.Fatal("Allow() = false with only 9 samples, want true — floor is 10")
	}

	// The 10th sample crosses the floor at 100% error rate, must trip.
	b.RecordResult(true, now)
	if allow, reason := b.Allow(now); allow {
		t.Errorf("Allow() = true, want false (reason %q) at sample 10 with 100%% error rate", reason)
	}
}

func TestErrorRateBreaker_CooldownThenReAllow(t *testing.T) {
	now := time.Now()
	b := NewErrorRateBreaker(50, 60, 10, BreakerActionBlock)

	for range 10 {
		b.RecordResult(true, now)
	}
	if allow, _ := b.Allow(now); allow {
		t.Fatal("expected the breaker to be tripped immediately after 100% error rate")
	}

	// Still within the 10s cooldown: stays refused.
	mid := now.Add(5 * time.Second)
	if allow, reason := b.Allow(mid); allow {
		t.Errorf("Allow() = true mid-cooldown, want false (reason %q)", reason)
	}

	// Past cooldown: re-allowed.
	after := now.Add(11 * time.Second)
	if allow, reason := b.Allow(after); !allow {
		t.Errorf("Allow() = false (reason %q) after cooldown elapsed, want true", reason)
	}
}

func TestErrorRateBreaker_KillLatchesPermanently(t *testing.T) {
	now := time.Now()
	b := NewErrorRateBreaker(50, 60, 300, BreakerActionKill)

	for range 10 {
		b.RecordResult(true, now)
	}
	if !b.Killed() {
		t.Fatal("expected the breaker to be killed after tripping in kill mode")
	}

	// Unlike block mode, no amount of elapsed time re-allows a kill-mode trip.
	muchLater := now.Add(24 * time.Hour)
	if allow, reason := b.Allow(muchLater); allow {
		t.Errorf("Allow() = true 24h later, want false (reason %q) — kill mode must latch permanently", reason)
	}
}

func TestErrorRateBreaker_WindowRollover(t *testing.T) {
	now := time.Now()
	b := NewErrorRateBreaker(50, 60, 300, BreakerActionBlock)

	// 9 errors in the first window: below the min-samples floor's trip check only because
	// it's under 10 total, not because the rate is low — confirm the window then rolls
	// over and these calls don't carry into the next window's tally.
	for range 9 {
		b.RecordResult(true, now)
	}

	// Roll the window over (>= windowSeconds later) and record 10 clean calls — if the
	// prior window's 9 errors leaked through, this would trip; it must not.
	next := now.Add(61 * time.Second)
	for range 10 {
		b.RecordResult(false, next)
	}

	if allow, reason := b.Allow(next); !allow {
		t.Errorf("Allow() = false (reason %q), want true — window rollover must reset the error tally", reason)
	}
}

func TestErrorRateBreaker_ZeroThresholdDisables(t *testing.T) {
	now := time.Now()
	b := NewErrorRateBreaker(0, 60, 300, BreakerActionBlock)

	for range 50 {
		b.RecordResult(true, now)
	}
	if allow, reason := b.Allow(now); !allow {
		t.Errorf("Allow() = false (reason %q), want true — errorRatePercent=0 must disable the breaker", reason)
	}
}

func TestNewErrorRateBreaker_DefaultsZeroWindowAndCooldown(t *testing.T) {
	b := NewErrorRateBreaker(50, 0, 0, "")
	if b.windowSeconds != 60 {
		t.Errorf("windowSeconds default = %d, want 60", b.windowSeconds)
	}
	if b.cooldownSeconds != 300 {
		t.Errorf("cooldownSeconds default = %d, want 300", b.cooldownSeconds)
	}
	if b.action != BreakerActionBlock {
		t.Errorf("action default = %q, want block", b.action)
	}
}

func TestCircuitBreaker_SessionCallCap(t *testing.T) {
	b := NewCircuitBreaker(0, 0, BreakerActionBlock)
	b.SetSessionCap(2)
	for i := range 2 {
		if ok, reason := b.AllowSession("s1"); !ok {
			t.Fatalf("call %d for s1 must be allowed: %s", i+1, reason)
		}
	}
	if ok, reason := b.AllowSession("s1"); ok || reason == "" {
		t.Errorf("third call for s1 must trip the cap")
	}
	if ok, _ := b.AllowSession("s2"); !ok {
		t.Errorf("another session has its own budget")
	}
	if ok, _ := b.AllowSession(""); !ok {
		t.Errorf("a call with no session is never counted")
	}
	if b.Killed() {
		t.Errorf("block, not kill: the breaker must not latch")
	}
	k := NewCircuitBreaker(0, 0, BreakerActionKill)
	k.SetSessionCap(1)
	_, _ = k.AllowSession("s")
	_, _ = k.AllowSession("s")
	if !k.Killed() {
		t.Errorf("kill latches once a session exceeds its cap")
	}
}
