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

package agentcard

import "testing"

func f(v float64) *float64 { return &v }

func TestRiskScore(t *testing.T) {
	hardened := RiskInputs{Sandboxed: true, GuardrailPolicy: true}
	cases := []struct {
		name        string
		in          RiskInputs
		wantScore   int32
		wantFactors int
	}{
		{"fully hardened, no metering", hardened, 0, 0},
		{"nothing configured", RiskInputs{DLPOff: true, PromptInjectionOff: true}, 60, 4},
		{"worst case", RiskInputs{DLPOff: true, PromptInjectionOff: true, PRCProvider: true,
			TrailingUSD: f(12), CostCeilingUSD: f(10)}, 100, 6},
		{"egress allow counts only once alongside a policy", RiskInputs{Sandboxed: true, GuardrailPolicy: true, EgressDefaultAllow: true}, 15, 1},
		{"no policy and egress allow still counts once", RiskInputs{Sandboxed: true, EgressDefaultAllow: true}, 15, 1},
		{"velocity at ceiling", RiskInputs{Sandboxed: true, GuardrailPolicy: true, TrailingUSD: f(10), CostCeilingUSD: f(10)}, 30, 1},
		{"velocity at half", RiskInputs{Sandboxed: true, GuardrailPolicy: true, TrailingUSD: f(5), CostCeilingUSD: f(10)}, 15, 1},
		{"velocity below half", RiskInputs{Sandboxed: true, GuardrailPolicy: true, TrailingUSD: f(4.99), CostCeilingUSD: f(10)}, 0, 0},
		{"no ceiling means no velocity", RiskInputs{Sandboxed: true, GuardrailPolicy: true, TrailingUSD: f(1e6)}, 0, 0},
		{"zero ceiling means no velocity", RiskInputs{Sandboxed: true, GuardrailPolicy: true, TrailingUSD: f(1), CostCeilingUSD: f(0)}, 0, 0},
		{"no metering means no velocity", RiskInputs{Sandboxed: true, GuardrailPolicy: true, CostCeilingUSD: f(10)}, 0, 0},
		{"an External agent: off the platform and so not sandboxed", RiskInputs{GuardrailPolicy: true, OffPlatform: true}, 35, 2},
		{"recent anomalies add behavior risk", RiskInputs{Sandboxed: true, GuardrailPolicy: true, RecentAnomalies: 3}, 20, 1},
		{"everything at once is capped at 100", RiskInputs{DLPOff: true, PromptInjectionOff: true, PRCProvider: true,
			TrailingUSD: f(12), CostCeilingUSD: f(10), RecentAnomalies: 1}, 100, 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			score, factors := RiskScore(tc.in)
			if score != tc.wantScore || len(factors) != tc.wantFactors {
				t.Errorf("RiskScore = %d %v, want %d with %d factors", score, factors, tc.wantScore, tc.wantFactors)
			}
			if score < 0 || score > 100 {
				t.Errorf("score %d out of range", score)
			}
		})
	}
}
