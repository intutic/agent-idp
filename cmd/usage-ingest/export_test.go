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
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/metering/billing"
)

// fakeExportStore is an in-memory outbox.
type fakeExportStore struct {
	rows     []metering.ExportRow
	exported map[string]bool
	listed   [][]string
}

func (f *fakeExportStore) ListUnexported(_ context.Context, agents []string, limit int) ([]metering.ExportRow, error) {
	f.listed = append(f.listed, agents)
	allowed := map[string]bool{}
	for _, a := range agents {
		allowed[a] = true
	}
	var out []metering.ExportRow
	for _, r := range f.rows {
		if !f.exported[r.IdempotencyKey] && allowed[r.Agent] && len(out) < limit {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeExportStore) MarkExported(_ context.Context, rows []metering.ExportRow, _ time.Time) error {
	for _, r := range rows {
		f.exported[r.IdempotencyKey] = true
	}
	return nil
}

// fakeSink records batches and answers from a script.
type fakeSink struct {
	batches [][]billing.Event
	answer  func(events []billing.Event) (billing.Result, error)
}

func (f *fakeSink) Send(_ context.Context, events []billing.Event) (billing.Result, error) {
	f.batches = append(f.batches, events)
	return f.answer(events)
}

func row(key, agent string, meter metering.Meter, source metering.Source, value float64) metering.ExportRow {
	return metering.ExportRow{UsageEvent: metering.UsageEvent{IdempotencyKey: key, Timestamp: time.Unix(1_700_000_000, 0),
		Tenant: "acme", Agent: agent, Session: "s1", Meter: meter, Value: value, Source: source}}
}

func TestBillingExporterPostsOnlyBilledAgentsAndMarksAcceptedRows(t *testing.T) {
	store := &fakeExportStore{exported: map[string]bool{}, rows: []metering.ExportRow{
		row("k1", "ma-ns-billed", metering.MeterTokensIn, metering.SourceLiteLLM, 10),
		row("k2", "ma-ns-billed", metering.MeterTokensIn, metering.SourceGuardian, 10),       // audit copy: never sent
		row("k3", "ma-ns-billed", metering.MeterSandboxSeconds, metering.SourceOperator, 60), // meter the policy left out
		row("k4", "ma-ns-quiet", metering.MeterTokensIn, metering.SourceLiteLLM, 5),          // no billing: stays put
		row("k5", "ma-ns-billed", metering.MeterUSDCost, metering.SourceLiteLLM, 0.25),
	}}
	cfg := newTelemetryConfig()
	billed := metering.BuiltInTelemetrySettings
	billed.Billing = &metering.BillingSettings{Exporter: billing.ExporterOpenMeter, Endpoint: "http://billing", Subject: "acct-1",
		CredentialKey: "ns--policy", Meters: []string{"tokens_in", "usd_cost"}}
	cfg.settings = map[string]metering.TelemetrySettings{"ma-ns-billed": billed, "ma-ns-quiet": metering.BuiltInTelemetrySettings}

	sink := &fakeSink{answer: func(events []billing.Event) (billing.Result, error) { return billing.Result{Accepted: events}, nil }}
	var gotOpts billing.Options
	e := newBillingExporter(store, cfg, func(key string) (string, bool) { return "tok-" + key, key == "ns--policy" })
	e.newSink = func(opts billing.Options) (billing.Sink, error) { gotOpts = opts; return sink, nil }

	n, err := e.exportOnce(context.Background())
	if err != nil || n != 4 {
		t.Fatalf("exportOnce = %d, %v; want the 4 rows of the billed agent listed", n, err)
	}
	if len(store.listed) != 1 || len(store.listed[0]) != 1 || store.listed[0][0] != "ma-ns-billed" {
		t.Errorf("outbox scoped to %v, want only the billed agent", store.listed)
	}
	if gotOpts != (billing.Options{Exporter: "openmeter", Endpoint: "http://billing", Token: "tok-ns--policy"}) {
		t.Errorf("sink built with %+v", gotOpts)
	}
	if len(sink.batches) != 1 || len(sink.batches[0]) != 2 {
		t.Fatalf("batches = %v, want one batch of the two billed rows", sink.batches)
	}
	ev := sink.batches[0][0]
	if ev.ID != "k1" || ev.Subject != "acct-1" || ev.Meter != "tokens_in" || ev.Value != 10 || ev.Agent != "ma-ns-billed" || ev.Session != "s1" {
		t.Errorf("event = %+v", ev)
	}
	for key, want := range map[string]bool{"k1": true, "k2": true, "k3": true, "k4": false, "k5": true} {
		if store.exported[key] != want {
			t.Errorf("exported[%s] = %v, want %v", key, store.exported[key], want)
		}
	}
}

func TestBillingExporterKeepsUndecidedRowsAndDropsRejectedOnes(t *testing.T) {
	store := &fakeExportStore{exported: map[string]bool{}, rows: []metering.ExportRow{
		row("ok", "ma-ns-a", metering.MeterTokensIn, metering.SourceLiteLLM, 1),
		row("bad", "ma-ns-a", metering.MeterTokensIn, metering.SourceLiteLLM, 2),
		row("later", "ma-ns-a", metering.MeterTokensIn, metering.SourceLiteLLM, 3),
	}}
	cfg := newTelemetryConfig()
	s := metering.BuiltInTelemetrySettings
	s.Billing = &metering.BillingSettings{Exporter: billing.ExporterLago, Endpoint: "http://lago", Subject: "sub", CredentialKey: "k"}
	cfg.settings = map[string]metering.TelemetrySettings{"ma-ns-a": s}

	sink := &fakeSink{answer: func(events []billing.Event) (billing.Result, error) {
		var res billing.Result
		for _, e := range events {
			switch e.ID {
			case "ok":
				res.Accepted = append(res.Accepted, e)
			case "bad":
				res.Rejected = append(res.Rejected, e)
			}
		}
		return res, errors.New("lago answered 502 for one event")
	}}
	e := newBillingExporter(store, cfg, func(string) (string, bool) { return "t", true })
	e.newSink = func(billing.Options) (billing.Sink, error) { return sink, nil }

	if _, err := e.exportOnce(context.Background()); err == nil {
		t.Fatal("want the sink's error surfaced")
	}
	if !store.exported["ok"] || !store.exported["bad"] || store.exported["later"] {
		t.Errorf("exported = %v; accepted and rejected leave the outbox, undecided stays", store.exported)
	}

	// The next pass re-sends only the undecided row.
	sink.answer = func(events []billing.Event) (billing.Result, error) { return billing.Result{Accepted: events}, nil }
	if _, err := e.exportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if last := sink.batches[len(sink.batches)-1]; len(last) != 1 || last[0].ID != "later" {
		t.Errorf("second pass sent %v, want only the undecided row", last)
	}
}

func TestBillingExporterWaitsForTheCredential(t *testing.T) {
	store := &fakeExportStore{exported: map[string]bool{}, rows: []metering.ExportRow{
		row("k", "ma-ns-a", metering.MeterTokensIn, metering.SourceLiteLLM, 1),
	}}
	cfg := newTelemetryConfig()
	s := metering.BuiltInTelemetrySettings
	s.Billing = &metering.BillingSettings{Exporter: billing.ExporterOpenMeter, Endpoint: "http://om", Subject: "sub", CredentialKey: "missing"}
	cfg.settings = map[string]metering.TelemetrySettings{"ma-ns-a": s}
	sink := &fakeSink{}
	e := newBillingExporter(store, cfg, dirCredentials(t.TempDir()))
	e.newSink = func(billing.Options) (billing.Sink, error) { return sink, nil }

	if _, err := e.exportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.batches) != 0 || store.exported["k"] {
		t.Errorf("nothing may be sent or marked without a credential: batches=%d exported=%v", len(sink.batches), store.exported)
	}
}

func TestBillingExporterSendsMemberRowsPerClusterOperator(t *testing.T) {
	member := func(key, operator string) metering.ExportRow {
		r := row(key, "ma-ns-placed", metering.MeterTokensIn, metering.SourceMember, 7)
		r.ClusterOperator = operator
		return r
	}
	for name, tc := range map[string]struct {
		setting map[string]bool
		sent    []string
	}{
		"default: Platform clusters only": {nil, []string{"m-platform"}},
		"both included":                   {map[string]bool{"Platform": true, "ThirdParty": true}, []string{"m-platform", "m-third"}},
		"both excluded":                   {map[string]bool{"Platform": false, "ThirdParty": false}, nil},
	} {
		store := &fakeExportStore{exported: map[string]bool{}, rows: []metering.ExportRow{member("m-platform", "Platform"), member("m-third", "ThirdParty")}}
		cfg := newTelemetryConfig()
		billed := metering.BuiltInTelemetrySettings
		billed.Billing = &metering.BillingSettings{Exporter: billing.ExporterOpenMeter, Endpoint: "http://billing", Subject: "acct-1",
			CredentialKey: "ns--policy", MemberReported: tc.setting}
		cfg.settings = map[string]metering.TelemetrySettings{"ma-ns-placed": billed}
		sink := &fakeSink{answer: func(events []billing.Event) (billing.Result, error) { return billing.Result{Accepted: events}, nil }}
		e := newBillingExporter(store, cfg, func(string) (string, bool) { return "tok", true })
		e.newSink = func(billing.Options) (billing.Sink, error) { return sink, nil }
		if _, err := e.exportOnce(context.Background()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var sent []string
		for _, batch := range sink.batches {
			for _, ev := range batch {
				sent = append(sent, ev.ID)
			}
		}
		if !slices.Equal(sent, tc.sent) {
			t.Errorf("%s: sent %v, want %v", name, sent, tc.sent)
		}
		if !store.exported["m-platform"] || !store.exported["m-third"] {
			t.Errorf("%s: every decided row leaves the outbox, sent or not: %v", name, store.exported)
		}
	}
}
