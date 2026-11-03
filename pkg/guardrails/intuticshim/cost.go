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
	"encoding/json"
	"strings"
)

// perTokenUSD is a small, compiled-in table of USD-per-1K-tokens for well-known models,
// used only by the circuit breaker's independent, local budget estimate — never by LiteLLM
// invoicing (LiteLLM's own spend tracking, verified live in M7, is the authoritative source
// for billing; this table exists so the circuit breaker can act as a fast, local safety net
// that doesn't depend on a round trip to LiteLLM's spend API — see the implementation
// plan's rationale for why guardian's circuit must be independent). Deliberately small:
// this is an approximation for loop-burn protection, not a pricing system.
var perTokenUSD = map[string]float64{
	"gpt-4o":          0.0025,
	"gpt-4o-mini":     0.00015,
	"gpt-4-turbo":     0.01,
	"gpt-3.5-turbo":   0.0005,
	"claude-opus":     0.015,
	"claude-sonnet":   0.003,
	"claude-haiku":    0.00025,
	"o1":              0.015,
	"o1-mini":         0.003,
	"deepseek-chat":   0.00014,
	"deepseek-reason": 0.00055,
}

// defaultPerTokenUSD is used for a model absent from perTokenUSD (including test doubles
// like mockllm) — a deliberately conservative (higher than typical) rate, so an unknown
// model errs toward tripping the circuit breaker sooner rather than never.
const defaultPerTokenUSD = 0.01

// usageResponse is the subset of a model response this package reads to estimate cost, in
// each API LiteLLM serves: OpenAI's chat completions and Responses (usage.total_tokens),
// Anthropic's Messages (usage.input_tokens and output_tokens) and Gemini's generateContent
// (usageMetadata.totalTokenCount, the model as modelVersion).
type usageResponse struct {
	Model         string     `json:"model"`
	ModelVersion  string     `json:"modelVersion"`
	Usage         usageBlock `json:"usage"`
	UsageMetadata struct {
		TotalTokenCount int `json:"totalTokenCount"`
	} `json:"usageMetadata"`
}

// usageBlock is a response's "usage" object. Anthropic reports prompt-cache tokens apart from
// input_tokens, and a coding agent's calls are mostly cache reads, so they are counted too.
type usageBlock struct {
	TotalTokens         int `json:"total_tokens"`
	InputTokens         int `json:"input_tokens"`
	OutputTokens        int `json:"output_tokens"`
	CacheCreationTokens int `json:"cache_creation_input_tokens"`
	CacheReadTokens     int `json:"cache_read_input_tokens"`
}

func (u usageBlock) in() int  { return u.InputTokens + u.CacheCreationTokens + u.CacheReadTokens }
func (u usageBlock) out() int { return u.OutputTokens }

// tokens is what the estimate prices: the API's own total when it gives one, else input plus output.
func (u usageBlock) tokens() int {
	if u.TotalTokens > 0 {
		return u.TotalTokens
	}
	return u.in() + u.out()
}

// rateFor is the USD per 1K tokens for a model: the longest name in perTokenUSD the model starts with
// (so "claude-haiku-5-5", "gpt-4o-2024-08-06" and "anthropic/claude-haiku-5-5" are found, and
// "gpt-4o-mini-2024-07-18" is gpt-4o-mini, not gpt-4o), else the conservative default.
func rateFor(model string) float64 {
	if i := strings.LastIndex(model, "/"); i >= 0 {
		model = model[i+1:]
	}
	best, rate := 0, defaultPerTokenUSD
	for name, r := range perTokenUSD {
		if len(name) > best && strings.HasPrefix(model, name) {
			best, rate = len(name), r
		}
	}
	return rate
}

// EstimateCostUSD parses a non-streaming JSON response body and returns an approximate USD
// cost using perTokenUSD. Returns 0 if the body isn't parseable as a usage-bearing response
// (e.g. an error response). A streamed answer is priced by usageTap (stream_usage.go) from the usage its
// events carry.
func EstimateCostUSD(body []byte) float64 {
	var resp usageResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return 0
	}
	tokens := resp.Usage.tokens()
	if tokens == 0 {
		tokens = resp.UsageMetadata.TotalTokenCount
	}
	if tokens == 0 {
		return 0
	}
	if resp.Model == "" {
		resp.Model = resp.ModelVersion
	}
	rate := rateFor(resp.Model)
	return float64(tokens) / 1000 * rate
}
