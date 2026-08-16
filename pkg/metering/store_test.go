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
	t.Cleanup(func() { s.Close() })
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

func TestStore_InsertIsIdempotent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	agent := fmt.Sprintf("test-agent-idem-%d", time.Now().UnixNano())
	ts := time.Now()

	e := UsageEvent{IdempotencyKey: "dup-key", Timestamp: ts, Tenant: "t1", Agent: agent, Meter: MeterTokensIn, Value: 100, Source: SourceLiteLLM}
	for i := 0; i < 3; i++ {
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
