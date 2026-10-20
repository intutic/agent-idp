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

// Package billing posts usage rows to a billing system. Two wire formats, both hand-rolled
// over net/http so this package (and cmd/usage-ingest, which is the only caller) carries no
// vendor SDK:
//
//   - OpenMeter: one CloudEvents batch (application/cloudevents-batch+json) to
//     POST {endpoint}/api/v1/events; the event id is the usage row's idempotency key, the
//     type is the meter, the subject is the resolved billing subject, data carries the value.
//   - Lago: POST {endpoint}/api/v1/events/batch with at most 100 events, transaction_id the
//     idempotency key, external_subscription_id the subject, code the meter; a 422 on a batch
//     falls back to one POST {endpoint}/api/v1/events per event so one rejected event does not
//     hold the rest of the batch back.
//
// Both systems dedupe on the id we send, so a batch re-posted after a crash between "accepted"
// and "marked exported" (see metering.Store.MarkExported) counts once.
package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Exporter names in TelemetryBillingSpec.exporter.
const (
	ExporterOpenMeter = "openmeter"
	ExporterLago      = "lago"
)

// Event is one usage row as the billing system sees it.
type Event struct {
	// ID is the row's idempotency key: what the billing system dedupes on.
	ID      string
	Time    time.Time
	Subject string
	// Meter is the usage meter (tokens_in, tokens_out, usd_cost, sandbox_seconds, a2a_calls).
	Meter string
	Value float64
	// Agent and Session travel as event properties for the invoice's own drill-down.
	Agent, Session string
}

// Result is what a Send did with the batch.
type Result struct {
	// Accepted are the events the billing system took (to be marked exported).
	Accepted []Event
	// Rejected are events the billing system refused as malformed (a 4xx that is not an
	// auth or rate-limit failure); re-posting them would refuse them again.
	Rejected []Event
}

// Sink posts events to one billing system.
type Sink interface {
	Send(ctx context.Context, events []Event) (Result, error)
}

// Options builds a Sink for a TelemetryPolicy's billing spec.
type Options struct {
	Exporter string
	Endpoint string
	Token    string
	// Client is the HTTP client; nil uses one with a 15 s timeout.
	Client *http.Client
}

// New returns the Sink for opts.Exporter, or an error naming an unknown exporter.
func New(opts Options) (Sink, error) {
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	base := strings.TrimRight(opts.Endpoint, "/")
	switch opts.Exporter {
	case ExporterOpenMeter:
		return &openMeter{base: base, token: opts.Token, client: client}, nil
	case ExporterLago:
		return &lago{base: base, token: opts.Token, client: client}, nil
	default:
		return nil, fmt.Errorf("billing: unknown exporter %q", opts.Exporter)
	}
}

// post sends body as JSON with the bearer token and returns the status and the reply body
// (capped) for error messages.
func post(ctx context.Context, client *http.Client, url, contentType, token string, body any) (int, string, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, "", fmt.Errorf("encoding billing request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", contentType)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("posting to %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	reply, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, string(reply), nil
}

func accepted(status int) bool { return status >= 200 && status < 300 }

// rejected reports a 4xx the billing system will keep answering for the same payload: not
// an auth failure (401/403) or a rate limit (429), which a later attempt may pass.
func rejected(status int) bool {
	return status >= 400 && status < 500 && status != http.StatusUnauthorized && status != http.StatusForbidden && status != http.StatusTooManyRequests
}
