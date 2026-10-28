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
	"io"
	"strings"
	"testing"
)

// The chunks Intutic 3.0.5 wrote itself, as Grok Build refused them: its held text under an id of
// its own and no created, and a tool call's held arguments with no id at all.
func TestTheProxysOwnChunksGetTheStreamsID(t *testing.T) {
	stream := ": intutic-refusal {}\n\n" +
		`data: {"choices":[{"delta":{"content":"held "},"finish_reason":null,"index":0}],` +
		`"id":"intutic-dlp-holdback","object":"chat.completion.chunk"}` + "\n\n" +
		`data: {"id":"chatcmpl-9","object":"chat.completion.chunk","created":1793000000,"model":"mockllm",` +
		`"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function",` +
		`"function":{"name":"reverse","arguments":""}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"text\":\"abc\"}"},"index":0}]},` +
		`"finish_reason":null,"index":0}],"object":"chat.completion.chunk"}` + "\n\n" +
		`data: {"choices":[{"delta":{"content":"[Intutic] Blocked tool call"},"finish_reason":null,"index":0}],` +
		`"id":"chatcmpl-intutic-response-gate","object":"chat.completion.chunk"}` + "\n\n" +
		"data: [DONE]\n\n"
	out, err := io.ReadAll(newChunkRepair(io.NopCloser(strings.NewReader(stream)), "mockllm"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	if !strings.HasPrefix(text, ": intutic-refusal {}\n\n") || !strings.HasSuffix(text, "data: [DONE]\n\n") {
		t.Errorf("comments and the end pass through: %q", text)
	}
	var chunks []map[string]any
	for l := range strings.SplitSeq(text, "\n") {
		if d, ok := strings.CutPrefix(l, "data: "); ok && d != "[DONE]" {
			var c map[string]any
			if err := json.Unmarshal([]byte(d), &c); err != nil {
				t.Fatalf("chunk %q: %v", d, err)
			}
			chunks = append(chunks, c)
		}
	}
	if len(chunks) != 4 {
		t.Fatalf("%d chunks: %s", len(chunks), text)
	}
	// Before the upstream's first chunk: an id and created of the guardian's, the asked-for model.
	if chunks[0]["id"] != "chatcmpl-intutic" || chunks[0]["created"] == nil || chunks[0]["model"] != "mockllm" {
		t.Errorf("first chunk = %v", chunks[0])
	}
	if chunks[1]["id"] != "chatcmpl-9" {
		t.Errorf("the upstream's own chunk changed: %v", chunks[1])
	}
	if chunks[2]["id"] != "chatcmpl-9" || chunks[2]["created"] != float64(1793000000) || chunks[2]["model"] != "mockllm" {
		t.Errorf("the held arguments' chunk = %v, want the stream's id, created and model", chunks[2])
	}
	if chunks[3]["id"] != "chatcmpl-9" || chunks[3]["created"] != float64(1793000000) {
		t.Errorf("the response gate's refusal chunk = %v, want the stream's id and created", chunks[3])
	}
	args := chunks[2]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["tool_calls"].([]any)[0]
	if args.(map[string]any)["function"].(map[string]any)["arguments"] != `{"text":"abc"}` {
		t.Errorf("the arguments changed: %v", args)
	}
}

// Intutic 3.0.5 sends a call's held arguments at [DONE], after the chunk that finished the choice:
// they go out before it.
func TestHeldArgumentsGoBeforeTheFinish(t *testing.T) {
	const chunk = `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m",`
	stream := chunk + `"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function",` +
		`"function":{"name":"shell","arguments":""}}]},"finish_reason":null}]}` + "\n\n" +
		chunk + `"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
		chunk + `"choices":[],"usage":{"total_tokens":3}}` + "\n\n" +
		`data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,` +
		`"function":{"arguments":"{\"command\":\"ls\"}"}}]},"finish_reason":null}]}` + "\n\n" +
		"data: [DONE]\n\n"
	out, err := io.ReadAll(newChunkRepair(io.NopCloser(strings.NewReader(stream)), "m"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	args, finish, usage, done := strings.Index(text, `"arguments":"{\"command\":\"ls\"}"`), strings.Index(text, `"finish_reason":"tool_calls"`),
		strings.Index(text, `"usage"`), strings.Index(text, "data: [DONE]")
	if args < 0 || finish < 0 || usage < 0 || done < 0 || args > finish || finish > usage || usage > done {
		t.Errorf("want the arguments, the finish, the usage, then [DONE]: %s", text)
	}
	if strings.Count(text, "data: ") != 5 {
		t.Errorf("every chunk once: %s", text)
	}
}

// Intutic 3.0.5's whole refusal has no created or model; the upstream's own answer is untouched.
func TestAWholeRefusalGetsCreatedAndModel(t *testing.T) {
	refusal := `{"choices":[{"finish_reason":"stop","index":0,"message":{"content":"[Intutic] Blocked tool call: reverse.",` +
		`"role":"assistant"}}],"id":"chatcmpl-intutic-cmd","object":"chat.completion","usage":{"total_tokens":0}}`
	var got map[string]any
	if err := json.Unmarshal(repairChatCompletion([]byte(refusal), "mockllm"), &got); err != nil {
		t.Fatal(err)
	}
	if got["model"] != "mockllm" || got["created"] == nil || got["id"] != "chatcmpl-intutic-cmd" {
		t.Errorf("repaired = %v", got)
	}
	own := `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[]}`
	if string(repairChatCompletion([]byte(own), "mockllm")) != own {
		t.Error("the upstream's own answer changed")
	}
}
