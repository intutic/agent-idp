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
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"time"
)

// chunkRepair passes a Chat Completions stream from the Intutic proxy through, repaired as
// Intutic 3.0.5 needs (docs/ecosystem/intutic-upstream.md, issue 3):
//   - each chunk the proxy wrote itself gets the stream's own id, created and model: it writes
//     them with none, or an id of its own (intutic-dlp-holdback, chatcmpl-intutic-response-gate,
//     ...) and no created, and a strict client (Grok Build's) refuses such a chunk;
//   - the tool-call arguments its output DLP held go before the chunk that ends the choice: it
//     sends them at [DONE], after the finish_reason chunk, and a client that assembles its calls
//     when the choice finishes (Goose's) runs them with no arguments. The finishing chunk, and
//     what follows it, waits for [DONE] while the proxy's own argument chunks go out first.
type chunkRepair struct {
	src      io.ReadCloser
	lines    *bufio.Reader
	out      bytes.Buffer
	id       json.RawMessage
	created  json.RawMessage
	model    json.RawMessage
	finished bool         // a chunk with a finish_reason has come
	held     bytes.Buffer // it, and the lines after it, until [DONE]
	done     bool
}

// newChunkRepair repairs src, a stream for a call that asked for model: the model a chunk gets
// before the upstream's first chunk names one.
func newChunkRepair(src io.ReadCloser, model string) *chunkRepair {
	m, _ := json.Marshal(model)
	return &chunkRepair{src: src, lines: bufio.NewReaderSize(src, 64<<10), model: m}
}

func (s *chunkRepair) Close() error { return s.src.Close() }

func (s *chunkRepair) Read(p []byte) (int, error) {
	for s.out.Len() == 0 && !s.done {
		line, err := s.lines.ReadBytes('\n')
		if len(line) > 0 {
			s.line(line)
		}
		if err != nil {
			s.release()
			s.done = true
		}
	}
	if s.out.Len() == 0 {
		return 0, io.EOF
	}
	return s.out.Read(p)
}

// release sends what waited for [DONE].
func (s *chunkRepair) release() {
	_, _ = s.held.WriteTo(&s.out)
}

// emit sends a line, or holds it after the choice finished.
func (s *chunkRepair) emit(line []byte) {
	if s.finished {
		s.held.Write(line)
		return
	}
	s.out.Write(line)
}

func (s *chunkRepair) line(line []byte) {
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if ok && bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		s.release()
		s.finished = false
		s.out.Write(line)
		return
	}
	var chunk map[string]json.RawMessage
	if !ok || json.Unmarshal(bytes.TrimSpace(data), &chunk) != nil || string(chunk["object"]) != `"chat.completion.chunk"` {
		s.emit(line)
		return
	}
	var id string
	_ = json.Unmarshal(chunk["id"], &id)
	if id != "" && len(chunk["created"]) > 0 && !strings.HasPrefix(id, "intutic-") {
		// The upstream's own chunk: the stream's id, created and model are its. The proxy's own
		// have no created (or an intutic- id): chatcmpl-intutic-response-gate's refusal too.
		s.id, s.created = chunk["id"], chunk["created"]
		if len(chunk["model"]) > 0 {
			s.model = chunk["model"]
		}
		if !s.finished && finishes(chunk) {
			s.finished = true
		}
		s.emit(line)
		return
	}
	if s.id == nil {
		s.id = json.RawMessage(`"chatcmpl-intutic"`)
	}
	if s.created == nil {
		s.created, _ = json.Marshal(time.Now().Unix())
	}
	chunk["id"], chunk["created"], chunk["model"] = s.id, s.created, s.model
	fixed, err := json.Marshal(chunk)
	if err != nil {
		s.out.Write(line)
		return
	}
	// The proxy's own chunk goes out at once: its held arguments belong before the finish.
	s.out.WriteString("data: ")
	s.out.Write(fixed)
	s.out.WriteByte('\n')
	if s.finished {
		s.out.WriteByte('\n') // the event's blank line, which waits with the held lines
	}
}

// finishes reports whether a chunk ends a choice (a non-null finish_reason).
func finishes(chunk map[string]json.RawMessage) bool {
	var choices []struct {
		FinishReason *string `json:"finish_reason"`
	}
	_ = json.Unmarshal(chunk["choices"], &choices)
	for _, c := range choices {
		if c.FinishReason != nil && *c.FinishReason != "" {
			return true
		}
	}
	return false
}

// repairChatCompletion gives a whole Chat Completions answer the proxy wrote itself (its
// refusal, chatcmpl-intutic-cmd) the created and model it has none of: the OpenAI schema requires
// both, and a strict client (pydantic-ai's, Microsoft Agent Framework's) rejects the answer
// without them. Any other body is returned as it is.
func repairChatCompletion(body []byte, model string) []byte {
	var answer map[string]json.RawMessage
	if json.Unmarshal(body, &answer) != nil || string(answer["object"]) != `"chat.completion"` ||
		(len(answer["created"]) > 0 && len(answer["model"]) > 0) {
		return body
	}
	if len(answer["created"]) == 0 {
		answer["created"], _ = json.Marshal(time.Now().Unix())
	}
	if len(answer["model"]) == 0 {
		answer["model"], _ = json.Marshal(model)
	}
	fixed, err := json.Marshal(answer)
	if err != nil {
		return body
	}
	return fixed
}
