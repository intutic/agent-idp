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

package decisionlog

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/intutic/agent-idp/pkg/litellm"
)

func TestAgentKeyMatchesTheLiteLLMKeyAlias(t *testing.T) {
	if got, want := AgentKey("team-a", "bot"), litellm.KeyAlias("team-a", "bot"); got != want {
		t.Fatalf("AgentKey = %q, litellm.KeyAlias = %q; usage_events and decision_logs must share the agent key", got, want)
	}
}

func TestSinkPostsBatchesAndNeverBlocks(t *testing.T) {
	var mu sync.Mutex
	var received []Event
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var batch []Event
		if err := json.Unmarshal(body, &batch); err != nil {
			t.Errorf("bad batch: %v", err)
		}
		mu.Lock()
		received = append(received, batch...)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	sink := NewSink(srv.URL)
	for range 3 {
		sink.Record(Event{Agent: "ma-ns-a", Source: SourceGateway, Direction: "request", Rule: "dlp.openai-api-key", Verdict: "ENHANCE"})
	}
	sink.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 3 {
		t.Fatalf("received %d events, want 3", len(received))
	}
	if received[0].Timestamp.IsZero() || time.Since(received[0].Timestamp) > time.Minute {
		t.Fatalf("Record must stamp a timestamp: %+v", received[0])
	}
}
