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

package guardrails

import "testing"

// TestVerdict_HoldNeverAllowed guards the D15 tri-state invariant directly: Allow() and
// Hold() must never both report true for the same verdict, for any Action value —
// including ActionHold, which is the whole point of the addition. A caller that only
// checks Allow() to gate an action must never accidentally let a HOLD through.
func TestVerdict_HoldNeverAllowed(t *testing.T) {
	for _, action := range []Action{ActionBypass, ActionEnhance, ActionHijack, ActionKill, ActionHold, Action("unknown-future-action")} {
		v := Verdict{Action: action}
		if v.Allow() && v.Hold() {
			t.Errorf("action %q: Allow()=true and Hold()=true simultaneously — a held verdict must never also read as allowed", action)
		}
	}
}

func TestVerdict_Allow(t *testing.T) {
	tests := []struct {
		action Action
		want   bool
	}{
		{ActionBypass, true},
		{ActionEnhance, true},
		{ActionHijack, false},
		{ActionKill, false},
		{ActionHold, false},
	}
	for _, tt := range tests {
		if got := (Verdict{Action: tt.action}).Allow(); got != tt.want {
			t.Errorf("Verdict{Action: %q}.Allow() = %v, want %v", tt.action, got, tt.want)
		}
	}
}

func TestVerdict_Hold(t *testing.T) {
	tests := []struct {
		action Action
		want   bool
	}{
		{ActionBypass, false},
		{ActionEnhance, false},
		{ActionHijack, false},
		{ActionKill, false},
		{ActionHold, true},
	}
	for _, tt := range tests {
		if got := (Verdict{Action: tt.action}).Hold(); got != tt.want {
			t.Errorf("Verdict{Action: %q}.Hold() = %v, want %v", tt.action, got, tt.want)
		}
	}
}
