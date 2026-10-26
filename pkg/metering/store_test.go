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

package metering

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/intutic/agent-idp/pkg/metering/decisionlog"
)

// These tests need a real Postgres — no in-process fake exists for the driver we use, and
// this session's established methodology (see pkg/ray, pkg/backends/vllmstandalone) is to
// verify against the real thing rather than trust a mock's behavioral assumptions. Set
// AGENTIDP_TEST_POSTGRES_DSN to run them (e.g. against the throwaway container
// charts/agent-idp/templates/metering/usage-postgres.yaml's image spins up identically in
// kind); they skip otherwise so `go test ./...` stays hermetic by default.
func testStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("AGENTIDP_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("AGENTIDP_TEST_POSTGRES_DSN not set — skipping Postgres-backed test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestStore_InsertAndSumByAgent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	agent := fmt.Sprintf("test-agent-%d", time.Now().UnixNano())

	events := []UsageEvent{
		{IdempotencyKey: "k1", Timestamp: time.Now(), Tenant: "t1", Agent: agent, Meter: MeterTokensIn, Value: 100, Source: SourceLiteLLM},
		{IdempotencyKey: "k2", Timestamp: time.Now(), Tenant: "t1", Agent: agent, Meter: MeterTokensOut, Value: 50, Source: SourceLiteLLM},
		{IdempotencyKey: "k3", Timestamp: time.Now(), Tenant: "t1", Agent: agent, Meter: MeterUSDCost, Value: 0.01, Source: SourceLiteLLM},
		{IdempotencyKey: "k4", Timestamp: time.Now(), Tenant: "t1", Agent: agent, Meter: MeterSandboxSeconds, Value: 30, Source: SourceOperator},
		// Guardian-sourced row for the same meter must NOT be summed (audit-only).
		{IdempotencyKey: "k5", Timestamp: time.Now(), Tenant: "t1", Agent: agent, Meter: MeterUSDCost, Value: 999, Source: SourceGuardian},
	}
	for _, e := range events {
		if err := s.Insert(ctx, e); err != nil {
			t.Fatalf("Insert(%s): %v", e.IdempotencyKey, err)
		}
	}

	got, err := s.SumByAgent(ctx, agent)
	if err != nil {
		t.Fatalf("SumByAgent: %v", err)
	}
	if got.LastEventTime.IsZero() {
		t.Fatalf("LastEventTime is zero, want a timestamp from one of the inserted events (including the guardian-sourced one)")
	}
	got.LastEventTime = time.Time{}
	want := AgentUsage{TokensIn: 100, TokensOut: 50, USDCost: 0.01, SandboxSeconds: 30}
	if got != want {
		t.Fatalf("SumByAgent = %+v, want %+v (guardian-sourced usd_cost row must be excluded)", got, want)
	}
}

func TestStore_SumsAVendorsTrafficFromItsEgressGatewayOnly(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	agent := fmt.Sprintf("test-vendor-%d", time.Now().UnixNano())
	since := time.Now().Add(-time.Minute)
	for _, e := range []UsageEvent{
		{IdempotencyKey: "v1", Timestamp: time.Now(), Tenant: "t1", Agent: agent, Meter: MeterVendorRequests, Value: 1, Source: SourceEgress},
		{IdempotencyKey: "v2", Timestamp: time.Now(), Tenant: "t1", Agent: agent, Meter: MeterVendorBytes, Value: 2048, Source: SourceEgress},
		{IdempotencyKey: "v3", Timestamp: time.Now(), Tenant: "t1", Agent: agent, Meter: MeterVendorRequests, Value: 1, Source: SourceEgress},
		{IdempotencyKey: "v4", Timestamp: time.Now(), Tenant: "t1", Agent: agent, Meter: MeterVendorRequests, Value: 7, Source: SourceGuardian},
		{IdempotencyKey: "v5", Timestamp: time.Now(), Tenant: "t1", Agent: agent, Meter: MeterA2ACalls, Value: 1, Source: SourceGateway},
	} {
		if err := s.Insert(ctx, e); err != nil {
			t.Fatalf("Insert(%s): %v", e.IdempotencyKey, err)
		}
	}
	for name, sum := range map[string]func() (AgentUsage, error){
		"agent":       func() (AgentUsage, error) { return s.SumByAgent(ctx, agent) },
		"agent since": func() (AgentUsage, error) { return s.SumByAgentSince(ctx, agent, since) },
	} {
		got, err := sum()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.VendorRequests != 2 || got.VendorBytes != 2048 || got.A2ACalls != 1 {
			t.Errorf("%s: %+v, want 2 vendor requests, 2048 bytes and 1 a2a call (no guardian row)", name, got)
		}
	}
	hours, err := s.HourlyTotals(ctx, agent, since.Truncate(time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	reported := map[Meter]float64{}
	for _, h := range hours {
		reported[h.Meter] += h.Value
	}
	if reported[MeterVendorRequests] != 2 || reported[MeterVendorBytes] != 2048 {
		t.Errorf("hourly totals %v", reported)
	}
}

func TestStore_SumBySession(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	agent := fmt.Sprintf("test-agent-%d", time.Now().UnixNano())
	sessionA := fmt.Sprintf("%s-session-a", agent)
	sessionB := fmt.Sprintf("%s-session-b", agent)

	events := []UsageEvent{
		{IdempotencyKey: "sa1", Timestamp: time.Now(), Agent: agent, Session: sessionA, Meter: MeterTokensIn, Value: 100, Source: SourceLiteLLM},
		{IdempotencyKey: "sa2", Timestamp: time.Now(), Agent: agent, Session: sessionA, Meter: MeterUSDCost, Value: 0.10, Source: SourceLiteLLM},
		{IdempotencyKey: "sb1", Timestamp: time.Now(), Agent: agent, Session: sessionB, Meter: MeterTokensIn, Value: 5, Source: SourceLiteLLM},
	}
	for _, e := range events {
		if err := s.Insert(ctx, e); err != nil {
			t.Fatalf("Insert(%s): %v", e.IdempotencyKey, err)
		}
	}

	got, err := s.SumBySession(ctx, sessionA)
	if err != nil {
		t.Fatalf("SumBySession: %v", err)
	}
	got.LastEventTime = time.Time{}
	want := AgentUsage{TokensIn: 100, USDCost: 0.10}
	if got != want {
		t.Fatalf("SumBySession(%s) = %+v, want %+v — must not include session B's usage", sessionA, got, want)
	}
}

func TestStore_SumByAgentSince(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	agent := fmt.Sprintf("test-agent-%d", time.Now().UnixNano())
	cutoff := time.Now()

	old := UsageEvent{IdempotencyKey: "old1", Timestamp: cutoff.Add(-time.Hour), Agent: agent, Meter: MeterTokensIn, Value: 999, Source: SourceLiteLLM}
	recent := UsageEvent{IdempotencyKey: "recent1", Timestamp: cutoff.Add(time.Minute), Agent: agent, Meter: MeterTokensIn, Value: 42, Source: SourceLiteLLM}
	for _, e := range []UsageEvent{old, recent} {
		if err := s.Insert(ctx, e); err != nil {
			t.Fatalf("Insert(%s): %v", e.IdempotencyKey, err)
		}
	}

	got, err := s.SumByAgentSince(ctx, agent, cutoff)
	if err != nil {
		t.Fatalf("SumByAgentSince: %v", err)
	}
	if got.TokensIn != 42 {
		t.Errorf("TokensIn = %d, want 42 (the pre-cutoff event must be excluded)", got.TokensIn)
	}
}

func TestStore_DeleteOlderThan(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	agent := fmt.Sprintf("test-agent-%d", time.Now().UnixNano())
	cutoff := time.Now()

	old := UsageEvent{IdempotencyKey: "del-old", Timestamp: cutoff.Add(-time.Hour), Agent: agent, Meter: MeterTokensIn, Value: 1, Source: SourceLiteLLM}
	recent := UsageEvent{IdempotencyKey: "del-recent", Timestamp: cutoff.Add(time.Minute), Agent: agent, Meter: MeterTokensIn, Value: 1, Source: SourceLiteLLM}
	for _, e := range []UsageEvent{old, recent} {
		if err := s.Insert(ctx, e); err != nil {
			t.Fatalf("Insert(%s): %v", e.IdempotencyKey, err)
		}
	}

	deleted, err := s.DeleteOlderThan(ctx, agent, cutoff)
	if err != nil {
		t.Fatalf("DeleteOlderThan: %v", err)
	}
	if deleted != 1 {
		t.Errorf("deleted = %d, want 1 (only the pre-cutoff row)", deleted)
	}

	got, err := s.SumByAgent(ctx, agent)
	if err != nil {
		t.Fatalf("SumByAgent: %v", err)
	}
	if got.TokensIn != 1 {
		t.Errorf("TokensIn after sweep = %d, want 1 (the recent row must survive)", got.TokensIn)
	}
}

func TestStore_InsertIsIdempotent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	agent := fmt.Sprintf("test-agent-idem-%d", time.Now().UnixNano())
	ts := time.Now()

	e := UsageEvent{IdempotencyKey: "dup-key", Timestamp: ts, Tenant: "t1", Agent: agent, Meter: MeterTokensIn, Value: 100, Source: SourceLiteLLM}
	for i := range 3 {
		if err := s.Insert(ctx, e); err != nil {
			t.Fatalf("Insert #%d: %v", i, err)
		}
	}

	got, err := s.SumByAgent(ctx, agent)
	if err != nil {
		t.Fatalf("SumByAgent: %v", err)
	}
	if got.TokensIn != 100 {
		t.Fatalf("TokensIn = %d after 3 redundant inserts of the same idempotency key, want 100 (no double count)", got.TokensIn)
	}
}

func TestStore_Buckets(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	agent := fmt.Sprintf("test-agent-%d", time.Now().UnixNano())
	from := time.Date(2026, 9, 18, 10, 0, 0, 0, time.UTC)
	at := func(minute, second int) time.Time {
		return from.Add(time.Duration(minute)*time.Minute + time.Duration(second)*time.Second)
	}

	events := []UsageEvent{
		// minute 0: two calls
		{IdempotencyKey: "a", Timestamp: at(0, 5), Agent: agent, Meter: MeterTokensIn, Value: 100, Source: SourceLiteLLM},
		{IdempotencyKey: "b", Timestamp: at(0, 5), Agent: agent, Meter: MeterTokensOut, Value: 20, Source: SourceLiteLLM},
		{IdempotencyKey: "c", Timestamp: at(0, 40), Agent: agent, Meter: MeterTokensIn, Value: 50, Source: SourceLiteLLM},
		{IdempotencyKey: "d", Timestamp: at(0, 40), Agent: agent, Meter: MeterUSDCost, Value: 0.25, Source: SourceLiteLLM},
		// minute 2: one call, plus a guardian row that must not count
		{IdempotencyKey: "e", Timestamp: at(2, 59), Agent: agent, Meter: MeterTokensIn, Value: 10, Source: SourceLiteLLM},
		{IdempotencyKey: "f", Timestamp: at(2, 1), Agent: agent, Meter: MeterTokensIn, Value: 999, Source: SourceGuardian},
		// minute 3 is outside [from, from+3m)
		{IdempotencyKey: "g", Timestamp: at(3, 0), Agent: agent, Meter: MeterTokensIn, Value: 7, Source: SourceLiteLLM},
	}
	for _, e := range events {
		if err := s.Insert(ctx, e); err != nil {
			t.Fatalf("Insert(%s): %v", e.IdempotencyKey, err)
		}
	}

	got, err := s.Buckets(ctx, agent, from, at(3, 0), time.Minute)
	if err != nil {
		t.Fatalf("Buckets: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("Buckets = %+v, want minutes 0 and 2 only", got)
	}
	if !got[0].Start.Equal(from) || got[0].Calls != 2 || got[0].Tokens != 170 || got[0].USD != 0.25 || got[0].TokensIn != 150 || got[0].TokensOut != 20 {
		t.Errorf("minute 0 = %+v", got[0])
	}
	if !got[1].Start.Equal(at(2, 0)) || got[1].Calls != 1 || got[1].Tokens != 10 {
		t.Errorf("minute 2 = %+v", got[1])
	}
}

func TestStore_RecordAnomalyIsIdempotent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	agent := fmt.Sprintf("test-agent-%d", time.Now().UnixNano())
	bucket := time.Date(2026, 9, 18, 10, 5, 0, 0, time.UTC)
	a := Anomaly{Agent: agent, Metric: "calls", BucketStart: bucket, Value: 30, Baseline: 2, Std: 2, Z: 14}

	for i, want := range []bool{true, false} {
		isNew, err := s.RecordAnomaly(ctx, a)
		if err != nil || isNew != want {
			t.Fatalf("RecordAnomaly #%d = %v, %v; want %v", i+1, isNew, err, want)
		}
	}
	a.Metric = "tokens" // same bucket, another metric: one anomalous bucket, counted once
	if _, err := s.RecordAnomaly(ctx, a); err != nil {
		t.Fatal(err)
	}
	for since, want := range map[time.Time]int{bucket.Add(-time.Hour): 1, bucket.Add(time.Minute): 0} {
		if n, err := s.CountAnomaliesSince(ctx, agent, since); err != nil || n != want {
			t.Errorf("CountAnomaliesSince(%s) = %d, %v; want %d", since, n, err, want)
		}
	}

	// A multivariate verdict carries its attribution through the store.
	a.Metric, a.Model, a.Attribution = "tokens_out_per_call", "iforest", map[string]float64{"tokens_out_per_call": 0.7, "usd_per_call": 0.3}
	a.BucketStart = bucket.Add(time.Minute)
	if _, err := s.RecordAnomaly(ctx, a); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListAnomaliesSince(ctx, agent, bucket, 10)
	if err != nil || len(rows) != 3 {
		t.Fatalf("ListAnomaliesSince = %+v, %v", rows, err)
	}
	if rows[0].Model != "iforest" || rows[0].Attribution["tokens_out_per_call"] != 0.7 || rows[1].Attribution != nil {
		t.Errorf("attribution round trip: %+v", rows)
	}
}

func TestStore_BlockBuckets(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	agent := fmt.Sprintf("test-agent-%d", time.Now().UnixNano())
	from := time.Date(2026, 9, 18, 10, 0, 0, 0, time.UTC)
	for i, verdict := range []string{"KILL", "HOLD_DENIED", "ENHANCE", "HIJACK"} {
		e := decisionlog.Event{Timestamp: from.Add(time.Duration(i*20) * time.Second), Agent: agent,
			Source: decisionlog.SourceGateway, Direction: "request", Verdict: verdict}
		if err := s.InsertDecision(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.BlockBuckets(ctx, agent, from, from.Add(2*time.Minute), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// 0s KILL, 20s HOLD_DENIED, 40s ENHANCE (not a block) in minute 0; 60s HIJACK in minute 1.
	if len(got) != 2 || got[0].Blocks != 2 || got[1].Blocks != 1 {
		t.Errorf("BlockBuckets = %+v", got)
	}
}

// The tenant-name migration strips LiteLLM's team-id prefix once, from LiteLLM rows only: a tenant
// whose own name starts with tenant- keeps it on every later start.
func TestStore_TenantNameMigrationRunsOnce(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	if _, err := s.db.ExecContext(ctx, `DELETE FROM metering_migrations WHERE name = 'tenant-name'`); err != nil {
		t.Fatal(err)
	}
	for _, e := range []UsageEvent{
		{IdempotencyKey: "mig-llm-" + suffix, Timestamp: time.Now(), Tenant: "tenant-tenant-x" + suffix, Agent: "a",
			Meter: MeterTokensIn, Value: 1, Source: SourceLiteLLM},
		{IdempotencyKey: "mig-gw-" + suffix, Timestamp: time.Now(), Tenant: "tenant-y" + suffix, Agent: "a", Meter: MeterA2ACalls, Value: 1, Source: SourceGateway},
	} {
		if err := s.Insert(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	tenantOf := func(key string) string {
		var tenant string
		if err := s.db.QueryRowContext(ctx, `SELECT tenant FROM usage_events WHERE idempotency_key = $1`, key).Scan(&tenant); err != nil {
			t.Fatal(err)
		}
		return tenant
	}
	for range 2 { // the first start migrates; the second must change nothing
		if _, err := s.db.ExecContext(ctx, schema); err != nil {
			t.Fatalf("schema: %v", err)
		}
		if got := tenantOf("mig-llm-" + suffix); got != "tenant-x"+suffix {
			t.Errorf("LiteLLM row tenant = %q, want the prefix stripped once", got)
		}
		if got := tenantOf("mig-gw-" + suffix); got != "tenant-y"+suffix {
			t.Errorf("gateway row tenant = %q, want it untouched", got)
		}
	}
}
