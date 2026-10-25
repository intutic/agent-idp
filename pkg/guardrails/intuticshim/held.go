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
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// A streamed model call held for approval is kept alive: past keepaliveAfter the guardian sends
// its 200 and event-stream headers, then an SSE comment every keepaliveEvery, so a client that
// drops a silent connection (Node's fetch: 300 s to the headers, 300 s between body bytes) waits
// the hold out. A short hold is answered as before, with its real status. A non-streamed call is
// not kept alive: the only keepalive that leaves its status unsent is a 1xx, which Python's
// http.client takes for the final answer.
const (
	keepaliveAfter = 20 * time.Second
	keepaliveEvery = 15 * time.Second
)

// heldResponse answers one model call through whatever holds it: once a keepalive has sent the
// 200, a denial or an upstream error is an SSE error event in the provider's own shape.
type heldResponse struct {
	http.ResponseWriter
	stream    bool // the request asked for a streamed answer
	anthropic bool // the request is Anthropic's Messages API (its error event differs)
	after     time.Duration
	every     time.Duration

	mu   sync.Mutex
	sent bool // the 200 and event-stream headers are written
}

func (p *Proxy) newHeldResponse(w http.ResponseWriter, path string, body []byte) *heldResponse {
	var req struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &req)
	h := &heldResponse{ResponseWriter: w, stream: req.Stream, anthropic: strings.HasSuffix(path, "/messages"),
		after: p.keepaliveAfter, every: p.keepaliveEvery}
	if h.after <= 0 {
		h.after = keepaliveAfter
	}
	if h.every <= 0 {
		h.every = keepaliveEvery
	}
	return h
}

// keepalive keeps a streamed call alive until the returned stop is called; stop returns once no
// keepalive write can follow.
func (h *heldResponse) keepalive(note string) (stop func()) {
	if !h.stream {
		return func() {}
	}
	done, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		timer := time.NewTimer(h.after)
		defer timer.Stop()
		for {
			select {
			case <-done:
				return
			case <-timer.C:
			}
			h.mu.Lock()
			if !h.sent {
				h.Header().Set("Content-Type", "text/event-stream")
				h.Header().Set("Cache-Control", "no-cache")
				h.WriteHeader(http.StatusOK)
				h.sent = true
			}
			_, err := fmt.Fprintf(h, ": %s\n\n", note)
			h.mu.Unlock()
			if err != nil {
				return
			}
			if f, ok := h.ResponseWriter.(http.Flusher); ok {
				f.Flush()
			}
			timer.Reset(h.every)
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done); <-exited }) }
}

func (h *heldResponse) headersSent() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sent
}

// fail answers the call with an error: its status, or an SSE error event once the 200 is sent.
func (h *heldResponse) fail(status int, message string) {
	if !h.headersSent() {
		writeError(h.ResponseWriter, status, message)
		return
	}
	var event []byte
	if h.anthropic {
		event, _ = json.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": anthropicErrorType(status), "message": message}})
		_, _ = fmt.Fprintf(h, "event: error\ndata: %s\n\n", event)
	} else {
		event, _ = json.Marshal(map[string]any{"error": map[string]any{"message": message, "code": status, "source": "guardian"}})
		_, _ = fmt.Fprintf(h, "data: %s\n\n", event)
	}
	if f, ok := h.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func anthropicErrorType(status int) string {
	switch status {
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusBadRequest:
		return "invalid_request_error"
	}
	return "api_error"
}

// relayStream copies a streamed upstream answer through: as it is, or, once a keepalive has
// sent the 200, its events alone (an upstream error becomes an error event).
func (h *heldResponse) relayStream(upstreamResp *http.Response) {
	if !h.headersSent() {
		relayStreaming(h.ResponseWriter, upstreamResp)
		return
	}
	if upstreamResp.StatusCode != http.StatusOK {
		h.failUpstream(upstreamResp)
		return
	}
	flusher, canFlush := h.ResponseWriter.(http.Flusher)
	buf := make([]byte, 4096)
	for {
		n, err := upstreamResp.Body.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			if canFlush {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

// failUpstream answers an upstream that did not stream, after the 200 was sent, as an error
// event carrying what it said.
func (h *heldResponse) failUpstream(upstreamResp *http.Response) {
	body, _ := io.ReadAll(io.LimitReader(upstreamResp.Body, 64<<10))
	msg := strings.TrimSpace(string(body))
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error.Message != "" {
		msg = e.Error.Message
	}
	status := upstreamResp.StatusCode
	if status == http.StatusOK {
		status = http.StatusBadGateway // a streamed request answered with something else
	}
	h.fail(status, fmt.Sprintf("upstream answered HTTP %d: %s", upstreamResp.StatusCode, msg))
}
