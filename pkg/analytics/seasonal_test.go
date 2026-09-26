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

package analytics

import (
	"strings"
	"testing"
)

// office is a working-day rhythm in calls per minute: quiet nights, eight an hour from nine to
// five (UTC).
func office(h int) float64 {
	if h >= 9 && h < 17 {
		return 8
	}
	return 0.5
}

// diurnal returns days of hourly per-minute means following shape, oldest first.
func diurnal(days int, shape func(h int) float64) []float64 {
	out := make([]float64, 0, days*SeasonPeriod)
	for range days {
		for h := range SeasonPeriod {
			out = append(out, shape(h))
		}
	}
	return out
}

func TestSeasonal(t *testing.T) {
	medium := ConfigFor(SensitivityMedium)
	week := diurnal(SeasonDays, office)
	quietHour := hour(0.5, 0, 1, 0.5) // the night hour that just ended
	cases := []struct {
		name      string
		series    Series
		value     float64
		anomalous bool
		model     string
		reason    string
	}{
		{"the first busy minute of the morning is expected at nine", Series{History: quietHour, Hourly: week, HourOfDay: 9}, 12, false, ModelSeasonal, ""},
		{"a real burst at nine still flags", Series{History: quietHour, Hourly: week, HourOfDay: 9}, 40, true, ModelSeasonal, ""},
		{"a busy minute at midnight flags", Series{History: quietHour, Hourly: week, HourOfDay: 0}, 12, true, ModelSeasonal, ""},
		{"quiet at a busy hour is not anomalous", Series{History: quietHour, Hourly: week, HourOfDay: 12}, 0, false, ModelSeasonal, ""},
		{"three days of history: judged by ewma, and it says so",
			Series{History: quietHour, Hourly: diurnal(3, office), HourOfDay: 9}, 12, true, ModelEWMA, "seasonal model needs 7 days"},
		{"a dormant week warms up",
			Series{History: quietHour, Hourly: diurnal(SeasonDays, func(int) float64 { return 0 }), HourOfDay: 9}, 12, false, ModelSeasonal, "warming up"},
	}
	for _, tc := range cases {
		got := New(ModelSeasonal).Detect(MetricCalls, tc.series, tc.value, medium)
		if got.Anomalous != tc.anomalous || got.Model != tc.model || !strings.Contains(got.Reason, tc.reason) {
			t.Errorf("%s: anomalous=%v model=%s reason=%q (z=%.2f baseline=%.2f std=%.2f), want %v/%s/%q",
				tc.name, got.Anomalous, got.Model, got.Reason, got.Z, got.Baseline, got.Std, tc.anomalous, tc.model, tc.reason)
		}
	}
}

// The hourly series ends at the last complete hour, so it rarely starts at midnight: the fit's
// seasonal positions must be read as hours from where the series starts (found live — a week
// starting at 17:00 UTC read nine o'clock's expectation from two in the morning's).
func TestSeasonal_SeriesNotStartingAtMidnight(t *testing.T) {
	week := diurnal(SeasonDays+1, office)[17 : 17+SeasonDays*SeasonPeriod] // 17:00 seven days ago onwards
	s := Series{History: hour(0.5, 0, 1, 0.5), Hourly: week, HourOfDay: 9, HourlyStart: 17}
	if got := New(ModelSeasonal).Detect(MetricCalls, s, 12, ConfigFor(SensitivityMedium)); got.Anomalous || got.Baseline < 6 {
		t.Fatalf("nine o'clock is busy whatever hour the series starts at: %+v", got)
	}
	s.HourOfDay = 2
	if got := New(ModelSeasonal).Detect(MetricCalls, s, 12, ConfigFor(SensitivityMedium)); !got.Anomalous {
		t.Fatalf("two in the morning is quiet: %+v", got)
	}
}

// The seasonal model exists for exactly this contrast: the same nine o'clock minute after a
// quiet night is a burst to the EWMA model and routine to the seasonal one.
func TestSeasonal_ContrastWithEWMA(t *testing.T) {
	s := Series{History: hour(0.5, 0, 1, 0.5), Hourly: diurnal(SeasonDays, office), HourOfDay: 9}
	if got := New(ModelEWMA).Detect(MetricCalls, s, 12, ConfigFor(SensitivityMedium)); !got.Anomalous || got.Model != ModelEWMA {
		t.Fatalf("ewma should flag the first busy minute after a quiet hour: %+v", got)
	}
	if got := New(ModelSeasonal).Detect(MetricCalls, s, 12, ConfigFor(SensitivityMedium)); got.Anomalous {
		t.Fatalf("seasonal should expect it: %+v", got)
	}
}

// A week that is busier on the last two days should pull the fitted level up: the model
// follows the agent, not the calendar average alone.
func TestHoltWinters_LevelFollowsRecentDays(t *testing.T) {
	steady := diurnal(SeasonDays, office)
	busier := diurnal(SeasonDays-2, office)
	for range 2 {
		for h := range SeasonPeriod {
			busier = append(busier, office(h)*2)
		}
	}
	steadyLevel, _, _ := holtWinters(steady, 0.1, 0.3)
	busierLevel, _, _ := holtWinters(busier, 0.1, 0.3)
	if busierLevel <= steadyLevel {
		t.Fatalf("level should rise with busier recent days: steady %.2f busier %.2f", steadyLevel, busierLevel)
	}
	if _, _, residual := holtWinters(steady, 0.1, 0.3); residual > 1e-9 {
		t.Fatalf("a perfectly repeating week fits with no residual, got %.4f", residual)
	}
}

func TestNew_UnknownModelIsEWMA(t *testing.T) {
	if New("").Name() != ModelEWMA || New("random-forest").Name() != ModelEWMA || New(ModelSeasonal).Name() != ModelSeasonal {
		t.Fatal("model selection")
	}
}
