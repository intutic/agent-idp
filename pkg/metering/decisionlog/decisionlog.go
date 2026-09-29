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

// Package decisionlog is the wire contract for guardrail decision logs: the record one
// guardrail verdict becomes (Event), and the non-blocking Sink that posts records to
// usage-ingest's POST /v1/decisions. Both emitters use it — the gateway ext-proc for verdicts
// on traffic through the gateway, the guardian for verdicts on an agent's own model calls —
// and usage-ingest stores what TelemetryPolicy.spec.decisionLogs asks it to keep (pkg/metering
// holds the table). Deliberately free of pkg/metering's Postgres driver: the guardian is a
// small sidecar binary with no database.
package decisionlog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
)

// Source identifies which enforcement point produced a decision.
const (
	// SourceGateway is the gateway ext-proc hook: inbound turns and outbound replies of
	// every call through the platform's A2A gateway.
	SourceGateway = "gateway"
	// SourceGuardian is an agent's guardian proxy: the model calls the agent itself makes.
	SourceGuardian = "guardian"
)

// Event is one guardrail decision worth keeping: every verdict that changed, blocked or
// held traffic (BYPASS is not logged — it is the absence of a decision).
type Event struct {
	// Timestamp is when the decision was made.
	Timestamp time.Time `json:"ts"`
	// Tenant is the agent's tenantRef, when known.
	Tenant string `json:"tenant,omitempty"`
	// Agent is the agent's metering key, AgentKey(namespace, name) — the same key
	// usage_events rows and the telemetry-policies ConfigMap use.
	Agent string `json:"agent"`
	// Session is the AgentSession the traffic belonged to, when known.
	Session string `json:"session,omitempty"`
	// Caller is the identity the gateway verified for the request, "<subject> (<issuer>)",
	// when it authenticates callers (agentgateway.inboundAuth).
	Caller string `json:"caller,omitempty"`
	// Source is SourceGateway or SourceGuardian.
	Source string `json:"source"`
	// Direction is "request" or "response".
	Direction string `json:"direction"`
	// Rule names the policy rule that fired (e.g. "dlp.openai-api-key", "loopburn").
	Rule string `json:"rule,omitempty"`
	// Verdict is the disposition: ENHANCE, HIJACK, KILL, HOLD, HOLD_APPROVED, HOLD_DENIED, ...
	Verdict string `json:"verdict"`
	// Reason is the human-readable explanation the enforcement point gave.
	Reason string `json:"reason,omitempty"`
}

// AgentKey is an agent's metering key: "ma-<namespace>-<name>", the LiteLLM key alias
// pkg/litellm.KeyAlias mints (duplicated, not imported, so the guardian binary stays free of
// that package; pkg/litellm's tests pin the two together).
func AgentKey(namespace, name string) string { return fmt.Sprintf("ma-%s-%s", namespace, name) }

// Sink posts Events to usage-ingest without ever blocking the request path: Record queues
// and returns; a background goroutine posts small batches. A full queue or a failed post
// drops records with a log line — a decision log is an audit trail, not a control; losing a
// record must never stall or fail the traffic it describes.
type Sink struct {
	url    string
	client *http.Client
	queue  chan Event
	wg     sync.WaitGroup
	once   sync.Once
	done   chan struct{}
}

const (
	queueSize     = 1024
	batchSize     = 64
	flushInterval = time.Second
	postTimeout   = 5 * time.Second
)

// NewSink starts a Sink posting to url (usage-ingest's .../v1/decisions).
func NewSink(url string) *Sink {
	s := &Sink{url: url, client: &http.Client{Timeout: postTimeout}, queue: make(chan Event, queueSize), done: make(chan struct{})}
	s.wg.Add(1)
	go s.run()
	return s
}

// Record queues e; never blocks.
func (s *Sink) Record(e Event) {
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now().UTC()
	}
	select {
	case s.queue <- e:
	default:
		log.Printf("decisionlog: queue full, dropping %s/%s decision for %s", e.Source, e.Direction, e.Agent)
	}
}

// Close flushes what is queued and stops the poster.
func (s *Sink) Close() {
	s.once.Do(func() { close(s.done) })
	s.wg.Wait()
}

func (s *Sink) run() {
	defer s.wg.Done()
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	var batch []Event
	flush := func() {
		if len(batch) == 0 {
			return
		}
		s.post(batch)
		batch = nil
	}
	for {
		select {
		case e := <-s.queue:
			batch = append(batch, e)
			if len(batch) >= batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-s.done:
			for {
				select {
				case e := <-s.queue:
					batch = append(batch, e)
				default:
					flush()
					return
				}
			}
		}
	}
}

func (s *Sink) post(batch []Event) {
	body, err := json.Marshal(batch)
	if err != nil {
		log.Printf("decisionlog: encoding %d decision(s): %v", len(batch), err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), postTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		log.Printf("decisionlog: building request: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		log.Printf("decisionlog: posting %d decision(s) to %s: %v", len(batch), s.url, err)
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		log.Printf("decisionlog: %s answered %d for %d decision(s)", s.url, resp.StatusCode, len(batch))
	}
}
