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
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
)

// anthropicStream is what the Anthropic Messages API streams (Claude Code): the input side arrives in
// message_start (cache tokens counted apart from input_tokens), the final output count in message_delta.
const anthropicStream = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"m1","model":"claude-haiku-5-5","usage":{"input_tokens":100,` +
	`"cache_creation_input_tokens":400,"cache_read_input_tokens":500,"output_tokens":1}}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello usage"}}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":50}}` + "\n\n" +
	"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"

func near(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

func drain(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(b)
}

func TestUsageTap_AnthropicStreamIsCountedOnceAndRelayedUnchanged(t *testing.T) {
	var spends []float64
	// One byte at a time: every SSE line is split across reads.
	tap := newUsageTap(io.NopCloser(iotest.OneByteReader(strings.NewReader(anthropicStream))), func(c float64) { spends = append(spends, c) })

	if got := drain(t, tap); got != anthropicStream {
		t.Fatalf("relayed body changed:\n got %q\nwant %q", got, anthropicStream)
	}
	_ = tap.Close()

	// 100 input + 400 cache write + 500 cache read + 50 output, at claude-haiku's rate.
	want := 1050.0 / 1000 * perTokenUSD["claude-haiku"]
	if len(spends) != 1 || !near(spends[0], want) {
		t.Errorf("spends = %v, want exactly one of %v", spends, want)
	}
}

func TestUsageTap_OpenAITrailingUsageChunk(t *testing.T) {
	const body = `data: {"model":"gpt-4o-mini","choices":[{"delta":{"content":"hi"}}]}` + "\n\n" +
		`data: {"model":"gpt-4o-mini","choices":[],"usage":{"prompt_tokens":30,"completion_tokens":10,"total_tokens":40}}` + "\n\n" +
		"data: [DONE]\n\n"
	var spends []float64
	tap := newUsageTap(io.NopCloser(strings.NewReader(body)), func(c float64) { spends = append(spends, c) })
	_ = drain(t, tap)
	want := 40.0 / 1000 * perTokenUSD["gpt-4o-mini"]
	if len(spends) != 1 || !near(spends[0], want) {
		t.Errorf("spends = %v, want exactly one of %v", spends, want)
	}
}

func TestUsageTap_NoUsageMeansNoSpendCall(t *testing.T) {
	var calls int
	tap := newUsageTap(io.NopCloser(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")), func(float64) { calls++ })
	_ = drain(t, tap)
	_ = tap.Close()
	if calls != 0 {
		t.Errorf("spend recorded %d times for a stream that reported no usage", calls)
	}
}

// A client that goes away mid-stream still pays for what the model produced so far.
func TestUsageTap_CloseBeforeEOFRecordsWhatWasSeenOnce(t *testing.T) {
	var spends []float64
	head := anthropicStream[:strings.Index(anthropicStream, "event: content_block_delta")]
	tap := newUsageTap(io.NopCloser(strings.NewReader(head)), func(c float64) { spends = append(spends, c) })
	buf := make([]byte, 4096)
	if _, err := tap.Read(buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	_ = tap.Close()
	_ = tap.Close()
	want := 1001.0 / 1000 * perTokenUSD["claude-haiku"] // message_start only: 100+400+500 in, 1 out
	if len(spends) != 1 || !near(spends[0], want) {
		t.Errorf("spends = %v, want exactly one of %v", spends, want)
	}
}

// A huge line must neither grow memory without bound nor stop the stream from being relayed.
func TestUsageTap_OversizedLineIsSkippedButRelayed(t *testing.T) {
	big := "data: " + strings.Repeat("x", 3<<20) + "\n\n"
	var spends []float64
	tap := newUsageTap(io.NopCloser(strings.NewReader(big+anthropicStream)), func(c float64) { spends = append(spends, c) })
	if got := drain(t, tap); len(got) != len(big)+len(anthropicStream) {
		t.Fatalf("relayed %d bytes, want %d", len(got), len(big)+len(anthropicStream))
	}
	if len(spends) != 1 {
		t.Errorf("spends = %v, want the usage after the oversized line to still be counted", spends)
	}
	if cap(tap.line) > 2*maxStreamLine {
		t.Errorf("the tap holds a %d-byte buffer after a 3 MiB line, want it bounded near %d", cap(tap.line), maxStreamLine)
	}
}

func TestRateFor_MatchesDatedAndProviderPrefixedModelNames(t *testing.T) {
	cases := map[string]float64{
		"claude-haiku-5-5":                perTokenUSD["claude-haiku"],
		"anthropic/claude-haiku-5-5":      perTokenUSD["claude-haiku"],
		"claude-sonnet-4-20250514":        perTokenUSD["claude-sonnet"],
		"gpt-4o-2024-08-06":               perTokenUSD["gpt-4o"],
		"gpt-4o-mini-2024-07-18":          perTokenUSD["gpt-4o-mini"], // the longest matching name wins
		"gpt-4o":                          perTokenUSD["gpt-4o"],
		"mockllm":                         defaultPerTokenUSD,
		"":                                defaultPerTokenUSD,
		"some-claude-haiku-lookalike-fwd": defaultPerTokenUSD, // only a leading name counts
	}
	for model, want := range cases {
		if got := rateFor(model); got != want {
			t.Errorf("rateFor(%q) = %v, want %v", model, got, want)
		}
	}
}

func TestEstimateCostUSD_AnthropicCountsCacheTokens(t *testing.T) {
	body := []byte(`{"model":"claude-haiku-5-5","usage":{"input_tokens":100,"cache_creation_input_tokens":400,"cache_read_input_tokens":500,"output_tokens":50}}`)
	want := 1050.0 / 1000 * perTokenUSD["claude-haiku"]
	if got := EstimateCostUSD(body); !near(got, want) {
		t.Errorf("EstimateCostUSD = %v, want %v", got, want)
	}
}

// The reason this exists (live, 2026-11-03): a Claude Code agent's streamed calls cost real money and the
// loopBurn USD cap never saw any of it. Here the second streamed call is refused after the first one crosses
// the cap.
func TestProxy_StreamedSpendTripsTheUSDCap(t *testing.T) {
	calls := 0
	upstream := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(anthropicStream))
	})
	cfg := Config{}
	cfg.LoopBurn.MaxUSDPerRun = 0.0002 // one 1050-token haiku call is about $0.00026
	cfg.LoopBurn.Action = BreakerActionKill
	p := NewProxy(upstream.URL, testUpstreamKey, cfg)

	first := httptest.NewRecorder()
	p.ServeHTTP(first, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"stream":true}`)))
	if first.Code != http.StatusOK || first.Body.String() != anthropicStream {
		t.Fatalf("first streamed call: status %d, body %q", first.Code, first.Body.String())
	}
	if !p.breaker.Killed() {
		t.Fatal("the breaker is not killed after a streamed call that crossed the USD cap")
	}

	second := httptest.NewRecorder()
	p.ServeHTTP(second, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"stream":true}`)))
	if second.Code != http.StatusForbidden {
		t.Errorf("second call status = %d, want 403 (killed, not retryable) once the streamed spend crossed the cap", second.Code)
	}
	if calls != 1 {
		t.Errorf("upstream was called %d times, want 1", calls)
	}
}
