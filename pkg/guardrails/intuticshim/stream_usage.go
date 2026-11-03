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
	"bytes"
	"encoding/json"
	"io"
	"sync"
)

// maxStreamLine bounds the one SSE line the tap holds at a time. A longer line is skipped (not read for
// usage), never buffered: the stream itself is relayed regardless.
const maxStreamLine = 1 << 20

// usageTap wraps a streamed (SSE) model answer, passing every byte through untouched while it reads the
// usage the events carry: Anthropic's message_start (input and cache tokens) and message_delta (the final
// output count), and OpenAI's trailing usage chunk. When the stream ends, or the caller closes it first,
// it reports the priced total once to onSpend, so the loopBurn USD cap sees streamed spend the way it sees
// a buffered answer's. Streamed answers are still not DLP-scanned (buffering them would defeat streaming).
type usageTap struct {
	io.ReadCloser
	onSpend func(costUSD float64)

	line     []byte
	overflow bool // the current line is past maxStreamLine: skip it up to its newline

	model          string
	in, out, total int // the highest seen of each, since an event repeats or finishes an earlier count

	once sync.Once
}

func newUsageTap(body io.ReadCloser, onSpend func(float64)) *usageTap {
	return &usageTap{ReadCloser: body, onSpend: onSpend}
}

func (t *usageTap) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if n > 0 {
		t.feed(p[:n])
	}
	if err != nil {
		t.finish()
	}
	return n, err
}

func (t *usageTap) Close() error {
	t.finish()
	return t.ReadCloser.Close()
}

func (t *usageTap) feed(chunk []byte) {
	for len(chunk) > 0 {
		nl := bytes.IndexByte(chunk, '\n')
		if nl < 0 {
			if !t.overflow {
				if len(t.line)+len(chunk) > maxStreamLine {
					t.overflow, t.line = true, nil
				} else {
					t.line = append(t.line, chunk...)
				}
			}
			return
		}
		if !t.overflow {
			if len(t.line)+nl <= maxStreamLine {
				t.line = append(t.line, chunk[:nl]...)
				t.event(t.line)
			}
		}
		t.line, t.overflow = t.line[:0], false
		chunk = chunk[nl+1:]
	}
}

// streamEvent is the part of an SSE event's JSON this reads: usage at the top (OpenAI's last chunk,
// Anthropic's message_delta) or inside "message" (Anthropic's message_start), and the model.
type streamEvent struct {
	Model   string     `json:"model"`
	Usage   usageBlock `json:"usage"`
	Message struct {
		Model string     `json:"model"`
		Usage usageBlock `json:"usage"`
	} `json:"message"`
	UsageMetadata struct {
		TotalTokenCount int `json:"totalTokenCount"`
	} `json:"usageMetadata"`
	ModelVersion string `json:"modelVersion"`
}

func (t *usageTap) event(line []byte) {
	payload, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r"), []byte("data:"))
	// Most events (every content delta) carry no usage; only the few that do are decoded.
	if !ok || !bytes.Contains(payload, []byte("sage")) { // "usage" and "usageMetadata"
		return
	}
	var ev streamEvent
	if json.Unmarshal(bytes.TrimSpace(payload), &ev) != nil {
		return
	}
	for _, m := range []string{ev.Model, ev.Message.Model, ev.ModelVersion} {
		if t.model == "" {
			t.model = m
		}
	}
	for _, u := range []usageBlock{ev.Usage, ev.Message.Usage} {
		t.in, t.out, t.total = max(t.in, u.in()), max(t.out, u.out()), max(t.total, u.TotalTokens)
	}
	t.total = max(t.total, ev.UsageMetadata.TotalTokenCount)
}

func (t *usageTap) finish() {
	t.once.Do(func() {
		tokens := t.total
		if tokens == 0 {
			tokens = t.in + t.out
		}
		if tokens > 0 && t.onSpend != nil {
			t.onSpend(float64(tokens) / 1000 * rateFor(t.model))
		}
	})
}
