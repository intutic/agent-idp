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
	"math"
	"testing"
	"time"
)

func TestMonthly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hourly float64
		want   string
	}{
		{"nothing", 0, "0"},
		{"whole cents below $10", 0.001, "730m"},
		{"half a cent rounds up", 0.0000069, "10m"},
		{"two digits from $10", 0.0137, "10"},
		{"$9.996 rounds to $10", 9.996 / 730, "10"},
		{"two digits above $100", 1, "730"},
		{"two digits above $1000", 1234.0 / 730, "1200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Monthly(tc.hourly)
			if got.String() != tc.want && got.AsDec().String() != tc.want {
				t.Errorf("Monthly(%v) = %s, want %s", tc.hourly, got.String(), tc.want)
			}
		})
	}
}

func TestPct(t *testing.T) {
	for v, want := range map[float64]string{0: "0%", 0.03: "3%", 0.446: "45%", 1: "100%"} {
		if got := Pct(v); got != want {
			t.Errorf("Pct(%v) = %s, want %s", v, got, want)
		}
	}
}

// Hours must not overstate how long something has been idle.
func TestHoursRoundsDown(t *testing.T) {
	for d, want := range map[time.Duration]string{0: "0h", 26 * time.Hour: "26h", 23*time.Hour + 59*time.Minute: "23h"} {
		if got := Hours(d); got != want {
			t.Errorf("Hours(%v) = %s, want %s", d, got, want)
		}
	}
}

// Prometheus answers 0/0 with NaN: that is "no data", never a measurement.
func TestKnownRejectsNonNumbers(t *testing.T) {
	if s := Known(0); !s.Known || s.Value != 0 {
		t.Errorf("Known(0) = %+v, want a known zero", s)
	}
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if s := Known(v); s.Known {
			t.Errorf("Known(%v) = %+v, want unknown", v, s)
		}
	}
}
