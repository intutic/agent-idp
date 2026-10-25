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

import "testing"

func TestEstimateCostUSD_KnownModel(t *testing.T) {
	body := []byte(`{"model":"gpt-4o","usage":{"total_tokens":2000}}`)
	got := EstimateCostUSD(body)
	want := 2000.0 / 1000 * 0.0025
	if got != want {
		t.Errorf("EstimateCostUSD = %v, want %v", got, want)
	}
}

func TestEstimateCostUSD_UnknownModelUsesDefaultRate(t *testing.T) {
	body := []byte(`{"model":"some-future-model","usage":{"total_tokens":1000}}`)
	got := EstimateCostUSD(body)
	want := 1000.0 / 1000 * defaultPerTokenUSD
	if got != want {
		t.Errorf("EstimateCostUSD = %v, want %v", got, want)
	}
}

func TestEstimateCostUSD_UnparseableOrZeroUsageReturnsZero(t *testing.T) {
	cases := [][]byte{
		[]byte(`not json`),
		[]byte(`{"error":"bad request"}`),
		[]byte(`{"model":"gpt-4o","usage":{"total_tokens":0}}`),
	}
	for _, body := range cases {
		if got := EstimateCostUSD(body); got != 0 {
			t.Errorf("EstimateCostUSD(%q) = %v, want 0", body, got)
		}
	}
}

// The breaker counts every API LiteLLM serves, not only OpenAI's.
func TestEstimateCostUSD_AnthropicAndGeminiUsage(t *testing.T) {
	cases := map[string]struct {
		body string
		want float64
	}{
		"anthropic messages":     {`{"model":"gpt-4o","usage":{"input_tokens":1500,"output_tokens":500}}`, 2000.0 / 1000 * 0.0025},
		"gemini generateContent": {`{"modelVersion":"gpt-4o","usageMetadata":{"totalTokenCount":2000}}`, 2000.0 / 1000 * 0.0025},
	}
	for name, tc := range cases {
		if got := EstimateCostUSD([]byte(tc.body)); got != tc.want {
			t.Errorf("%s: EstimateCostUSD = %v, want %v", name, got, tc.want)
		}
	}
}
