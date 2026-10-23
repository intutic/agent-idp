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

package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/metering/billing"
)

// exportBatchSize bounds one export pass: the outbox is drained in passes of this many rows,
// oldest first, one pass per exportInterval (or back to back while a pass fills up).
const exportBatchSize = 500

// exportStore is what the billing exporter needs from metering.Store.
type exportStore interface {
	ListUnexported(ctx context.Context, agents []string, limit int) ([]metering.ExportRow, error)
	MarkExported(ctx context.Context, rows []metering.ExportRow, at time.Time) error
}

// credentialReader reads the bearer token for a BillingSettings.CredentialKey — the file of
// that name in the billing-credentials Secret the operator projects and the chart mounts.
type credentialReader func(key string) (string, bool)

// dirCredentials reads tokens from dir, one file per key, on every call (a Secret mount is
// updated in place by the kubelet; reading it late is how a rotated token takes effect).
func dirCredentials(dir string) credentialReader {
	return func(key string) (string, bool) {
		if dir == "" || key == "" || strings.ContainsAny(key, "/\\") {
			return "", false
		}
		raw, err := os.ReadFile(filepath.Join(dir, key))
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(string(raw)), true
	}
}

// billingExporter drains the usage_events outbox into the billing systems the agents'
// TelemetryPolicies name. Single replica by design: usage-ingest is one Deployment, and two
// exporters would post the same rows twice (dedupe upstream would absorb it, but nothing is
// gained). A row becomes exported only after the billing system accepted it.
type billingExporter struct {
	store       exportStore
	cfg         *telemetryConfig
	credentials credentialReader
	newSink     func(billing.Options) (billing.Sink, error)
	now         func() time.Time
	// sinks caches one Sink per (exporter, endpoint, token), so a rotated token gets a new one.
	sinks map[billing.Options]billing.Sink
}

func newBillingExporter(store exportStore, cfg *telemetryConfig, credentials credentialReader) *billingExporter {
	return &billingExporter{store: store, cfg: cfg, credentials: credentials, newSink: billing.New, now: time.Now, sinks: map[billing.Options]billing.Sink{}}
}

// run exports every interval until ctx is done.
func (e *billingExporter) run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for {
				n, err := e.exportOnce(ctx)
				if err != nil {
					log.Printf("usage-ingest: billing export pass failed: %v", err)
				}
				if n < exportBatchSize {
					break
				}
			}
		}
	}
}

// exportOnce runs one pass and returns how many rows it listed (a full batch means more
// may be waiting).
func (e *billingExporter) exportOnce(ctx context.Context) (int, error) {
	// The outbox is scoped to the agents whose settings carry billing right now; an agent
	// whose policy dropped billing keeps its rows unexported and out of the way.
	settings := map[string]metering.TelemetrySettings{}
	var agents []string
	for _, agent := range e.cfg.agents() {
		s := e.cfg.get(agent)
		if s.Billing != nil {
			settings[agent] = s
			agents = append(agents, agent)
		}
	}
	rows, err := e.store.ListUnexported(ctx, agents, exportBatchSize)
	if err != nil || len(rows) == 0 {
		return len(rows), err
	}

	// Group by destination; rows that are not for the billing system (a guardian's audit-only
	// copy, a meter the policy left out) are marked exported without being sent.
	var skipped []metering.ExportRow
	destinations := map[billing.Options]*destination{}
	var order []billing.Options
	for _, row := range rows {
		b := settings[row.Agent].Billing
		// A member cluster's report bills as TelemetryPolicy billing.memberReported says.
		member := row.Source == metering.SourceMember && b.ExportsMember(row.ClusterOperator)
		if b == nil || (!metering.BillingAuthoritative(row.Meter, row.Source) && !member) || !b.Exports(row.Meter) {
			skipped = append(skipped, row)
			continue
		}
		token, ok := e.credentials(b.CredentialKey)
		if !ok {
			// Nothing to authenticate with yet (the Secret has not been projected); the row
			// stays in the outbox for the next pass.
			continue
		}
		opts := billing.Options{Exporter: b.Exporter, Endpoint: b.Endpoint, Token: token}
		d := destinations[opts]
		if d == nil {
			d = &destination{}
			destinations[opts] = d
			order = append(order, opts)
		}
		d.rows = append(d.rows, row)
		d.events = append(d.events, billing.Event{ID: row.IdempotencyKey, Time: row.Timestamp, Subject: b.Subject,
			Meter: string(row.Meter), Value: row.Value, Agent: row.Agent, Session: row.Session})
	}
	if len(skipped) > 0 {
		if err := e.store.MarkExported(ctx, skipped, e.now()); err != nil {
			return len(rows), err
		}
	}

	var firstErr error
	for _, opts := range order {
		d := destinations[opts]
		sink := e.sinks[opts]
		if sink == nil {
			s, err := e.newSink(opts)
			if err != nil {
				log.Printf("usage-ingest: billing export to %s (%s) skipped: %v", opts.Endpoint, opts.Exporter, err)
				continue
			}
			sink, e.sinks[opts] = s, s
		}
		result, err := sink.Send(ctx, d.events)
		if err != nil {
			log.Printf("usage-ingest: billing export to %s (%s): %v", opts.Endpoint, opts.Exporter, err)
			if firstErr == nil {
				firstErr = err
			}
		}
		done := d.decided(result)
		if len(result.Rejected) > 0 {
			log.Printf("usage-ingest: %s refused %d event(s) as malformed; marked exported so they do not block the outbox (first: %s)",
				opts.Exporter, len(result.Rejected), result.Rejected[0].ID)
		}
		if len(done) > 0 {
			if err := e.store.MarkExported(ctx, done, e.now()); err != nil {
				return len(rows), err
			}
			log.Printf("usage-ingest: exported %d usage row(s) to %s (%s)", len(result.Accepted), opts.Endpoint, opts.Exporter)
		}
	}
	return len(rows), firstErr
}

// destination is one billing system's share of a pass: the rows and the events made of them.
type destination struct {
	rows   []metering.ExportRow
	events []billing.Event
}

// decided returns the rows whose events the billing system accepted or rejected — both leave
// the outbox; only an undecided event (a transport error, a 5xx) stays for the next pass.
func (d *destination) decided(result billing.Result) []metering.ExportRow {
	settled := make(map[string]bool, len(result.Accepted)+len(result.Rejected))
	for _, e := range result.Accepted {
		settled[e.ID] = true
	}
	for _, e := range result.Rejected {
		settled[e.ID] = true
	}
	var out []metering.ExportRow
	for _, row := range d.rows {
		if settled[row.IdempotencyKey] {
			out = append(out, row)
		}
	}
	return out
}
