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
	"math"
	"testing"
	"time"
)

func TestHourlyTotal_Accept(t *testing.T) {
	now := time.Date(2026, 10, 23, 14, 30, 0, 0, time.UTC)
	hour := now.Truncate(time.Hour)
	for name, tc := range map[string]struct {
		h    HourlyTotal
		want bool
	}{
		"current hour":        {HourlyTotal{Start: hour, Meter: MeterTokensIn, Value: 10}, true},
		"24 hours ago":        {HourlyTotal{Start: hour.Add(-24 * time.Hour), Meter: MeterUSDCost, Value: 0.5}, true},
		"older than 25h":      {HourlyTotal{Start: hour.Add(-25 * time.Hour), Meter: MeterTokensIn, Value: 1}, false},
		"future hour":         {HourlyTotal{Start: hour.Add(time.Hour), Meter: MeterTokensIn, Value: 1}, false},
		"not on the hour":     {HourlyTotal{Start: hour.Add(time.Minute), Meter: MeterTokensIn, Value: 1}, false},
		"negative":            {HourlyTotal{Start: hour, Meter: MeterA2ACalls, Value: -1}, false},
		"NaN":                 {HourlyTotal{Start: hour, Meter: MeterA2ACalls, Value: math.NaN()}, false},
		"infinite":            {HourlyTotal{Start: hour, Meter: MeterSandboxSeconds, Value: math.Inf(1)}, false},
		"over the cap":        {HourlyTotal{Start: hour, Meter: MeterUSDCost, Value: 2e6}, false},
		"unknown meter":       {HourlyTotal{Start: hour, Meter: "gpu_seconds", Value: 1}, false},
		"non-UTC on the hour": {HourlyTotal{Start: hour.In(time.FixedZone("IST", 5*3600+1800)), Meter: MeterTokensOut, Value: 1}, true},
	} {
		if got := tc.h.Accept(now); got != tc.want {
			t.Errorf("%s: Accept = %v, want %v", name, got, tc.want)
		}
	}
}

func TestBillingSettings_ExportsMember(t *testing.T) {
	var none *BillingSettings
	if none.ExportsMember("Platform") {
		t.Error("no billing exports nothing")
	}
	def := &BillingSettings{}
	if !def.ExportsMember("Platform") || def.ExportsMember("ThirdParty") {
		t.Error("by default Platform clusters' reports are exported and ThirdParty ones' are not")
	}
	all := &BillingSettings{MemberReported: map[string]bool{"Platform": false, "ThirdParty": true}}
	if all.ExportsMember("Platform") || !all.ExportsMember("ThirdParty") {
		t.Error("the setting decides per operator")
	}
}

func TestStore_MemberReports(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	agent := fmt.Sprintf("team/member-%d", time.Now().UnixNano())
	now := time.Now().UTC()
	hour := now.Truncate(time.Hour)
	report := func(tokens float64) MemberReport {
		return MemberReport{Cluster: "eu", Operator: "ThirdParty", Tenant: "acme", Agent: agent, Hours: []HourlyTotal{
			{Start: hour.Add(-2 * time.Hour), Meter: MeterTokensIn, Value: 100},
			{Start: hour, Meter: MeterTokensIn, Value: tokens},
			{Start: hour, Meter: MeterUSDCost, Value: -5}, // refused
		}}
	}
	if n, err := s.UpsertMemberReport(ctx, report(10), now); err != nil || n != 2 {
		t.Fatalf("first report stored %d, %v; want 2", n, err)
	}
	// A later report of the same hours replaces them: no double count.
	if _, err := s.UpsertMemberReport(ctx, report(30), now); err != nil {
		t.Fatal(err)
	}
	sums, err := s.SumMemberReportedByAgentSince(ctx, agent, hour.Add(-3*time.Hour))
	if err != nil || len(sums) != 1 || sums[0].Cluster != "eu" || sums[0].Operator != "ThirdParty" || sums[0].TokensIn != 130 || sums[0].USDCost != 0 {
		t.Fatalf("sums = %+v, %v; want eu (ThirdParty) with 130 tokens in", sums, err)
	}
	if tenant, err := s.SumMemberReportedByTenantSince(ctx, "acme", hour.Add(-3*time.Hour)); err != nil || len(tenant) == 0 {
		t.Errorf("tenant sums = %+v, %v", tenant, err)
	}
	// Member rows are never billing-authoritative: the hub's own sums leave them out.
	if u, err := s.SumByAgent(ctx, agent); err != nil || u.TokensIn != 0 {
		t.Errorf("SumByAgent = %+v, %v; want no tokens from member rows", u, err)
	}

	// Only the settled hour (ended over ten minutes ago) is in the billing outbox.
	rows, err := s.ListUnexported(ctx, []string{agent}, 10)
	if err != nil || len(rows) != 1 || !rows[0].Timestamp.Equal(hour.Add(-2*time.Hour)) || rows[0].ClusterOperator != "ThirdParty" {
		t.Fatalf("outbox = %+v, %v; want the settled hour only", rows, err)
	}
	// An exported hour keeps what was billed.
	if err := s.MarkExported(ctx, rows, now); err != nil {
		t.Fatal(err)
	}
	later := report(30)
	later.Hours[0].Value = 999
	if _, err := s.UpsertMemberReport(ctx, later, now); err != nil {
		t.Fatal(err)
	}
	if sums, _ := s.SumMemberReportedByAgentSince(ctx, agent, hour.Add(-3*time.Hour)); len(sums) != 1 || sums[0].TokensIn != 130 {
		t.Errorf("sums after a re-report of an exported hour = %+v, want 130", sums)
	}
}

func TestStore_HourlyTotals(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	agent := fmt.Sprintf("team/hourly-%d", time.Now().UnixNano())
	hour := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	for i, e := range []UsageEvent{
		{Timestamp: hour.Add(5 * time.Minute), Meter: MeterTokensIn, Value: 3, Source: SourceLiteLLM},
		{Timestamp: hour.Add(50 * time.Minute), Meter: MeterTokensIn, Value: 4, Source: SourceLiteLLM},
		{Timestamp: hour.Add(10 * time.Minute), Meter: MeterTokensIn, Value: 100, Source: SourceGuardian}, // audit copy
		{Timestamp: hour.Add(10 * time.Minute), Meter: MeterSandboxSeconds, Value: 60, Source: SourceOperator},
		{Timestamp: hour.Add(70 * time.Minute), Meter: MeterA2ACalls, Value: 1, Source: SourceGateway},
	} {
		e.IdempotencyKey, e.Tenant, e.Agent = fmt.Sprintf("%s-%d", agent, i), "t", agent
		if err := s.Insert(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.HourlyTotals(ctx, agent, hour, hour.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := []HourlyTotal{
		{Start: hour, Meter: MeterSandboxSeconds, Value: 60},
		{Start: hour, Meter: MeterTokensIn, Value: 7},
		{Start: hour.Add(time.Hour), Meter: MeterA2ACalls, Value: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("totals = %+v, want %+v", got, want)
	}
	for i := range want {
		if !got[i].Start.Equal(want[i].Start) || got[i].Meter != want[i].Meter || got[i].Value != want[i].Value {
			t.Errorf("totals[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}
