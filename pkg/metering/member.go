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
	"time"
)

// Member-reported usage (Fleet v2): a member cluster meters a placed agent's copy itself and
// reports closed and current hours (HourlyTotals); the hub stores them as SourceMember rows, one
// per (cluster, agent, meter, hour), replaced by each later report until billing exports it.

// HourlyTotal is one hour of one meter.
type HourlyTotal struct {
	Start time.Time
	Meter Meter
	Value float64
}

// HourlyTotals sums agent's billing-authoritative usage per hour and meter for hours starting in
// [from, to), oldest first: what a member reports to its hub.
func (s *Store) HourlyTotals(ctx context.Context, agent string, from, to time.Time) ([]HourlyTotal, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT date_bin('1 hour', ts, TIMESTAMPTZ 'epoch') AS hour, meter, SUM(value)
		FROM usage_events
		WHERE agent = $1 AND ts >= $2 AND ts < $3 AND (
			(meter IN ($4, $5, $6) AND source = $7) OR (meter = $8 AND source = $9) OR (meter = $10 AND source = $11) OR
			(meter IN ($12, $13) AND source = $14))
		GROUP BY hour, meter ORDER BY hour, meter`,
		agent, from, to, string(MeterTokensIn), string(MeterTokensOut), string(MeterUSDCost), string(SourceLiteLLM),
		string(MeterSandboxSeconds), string(SourceOperator), string(MeterA2ACalls), string(SourceGateway),
		string(MeterVendorRequests), string(MeterVendorBytes), string(SourceEgress))
	if err != nil {
		return nil, fmt.Errorf("hourly totals for agent %q: %w", agent, err)
	}
	defer func() { _ = rows.Close() }()
	var out []HourlyTotal
	for rows.Next() {
		var h HourlyTotal
		var meter string
		if err := rows.Scan(&h.Start, &meter, &h.Value); err != nil {
			return nil, fmt.Errorf("scanning hourly totals: %w", err)
		}
		h.Start, h.Meter = h.Start.UTC(), Meter(meter)
		out = append(out, h)
	}
	return out, rows.Err()
}

// MemberReport is one cluster's report of one agent's usage, as the hub stores it.
type MemberReport struct {
	// Cluster is the FleetCluster's name; Operator who runs it (Platform, ThirdParty).
	Cluster, Operator string
	Tenant, Agent     string
	Hours             []HourlyTotal
}

// memberHourCap bounds one reported hour of each meter: a member's word is believed, not
// without limit.
var memberHourCap = map[Meter]float64{
	MeterTokensIn: 1e10, MeterTokensOut: 1e10, MeterUSDCost: 1e6, MeterSandboxSeconds: 3600 * 1e5, MeterA2ACalls: 1e8,
	MeterVendorRequests: 1e8, MeterVendorBytes: 1e13,
}

// Accept reports whether h is a believable hour to store from a report at now: a known meter, a
// finite value in [0, its cap], and an hour start on the hour within the last 25 hours.
func (h HourlyTotal) Accept(now time.Time) bool {
	limit, known := memberHourCap[h.Meter]
	start := h.Start.UTC()
	return known && !math.IsNaN(h.Value) && h.Value >= 0 && h.Value <= limit &&
		start.Equal(start.Truncate(time.Hour)) && !start.After(now) && start.After(now.Add(-25*time.Hour))
}

// MemberKey is a member row's idempotency key: one row per cluster, agent, meter and hour.
func MemberKey(cluster, agent string, meter Meter, hour time.Time) string {
	return fmt.Sprintf("member:%s:%s:%s:%d", cluster, agent, meter, hour.Unix())
}

// UpsertMemberReport stores r's acceptable hours as SourceMember rows, replacing a row's value
// with the latest report's until billing exports it; an exported hour keeps what was billed.
// It returns how many hours it stored.
func (s *Store) UpsertMemberReport(ctx context.Context, r MemberReport, now time.Time) (int, error) {
	n := 0
	for _, h := range r.Hours {
		if !h.Accept(now) {
			continue
		}
		hour := h.Start.UTC()
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO usage_events (idempotency_key, ts, tenant, agent, meter, value, source, cluster, cluster_operator)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (idempotency_key, ts) DO UPDATE SET value = EXCLUDED.value
			WHERE usage_events.exported_at IS NULL`,
			MemberKey(r.Cluster, r.Agent, h.Meter, hour), hour, r.Tenant, r.Agent, string(h.Meter), h.Value,
			string(SourceMember), r.Cluster, r.Operator); err != nil {
			return n, fmt.Errorf("storing %s's report of agent %q: %w", r.Cluster, r.Agent, err)
		}
		n++
	}
	return n, nil
}

// ClusterUsage is the usage one member cluster reported, summed.
type ClusterUsage struct {
	Cluster, Operator string
	AgentUsage
}

// SumMemberReportedByAgentSince sums agent's member-reported usage at or after since, by cluster.
func (s *Store) SumMemberReportedByAgentSince(ctx context.Context, agent string, since time.Time) ([]ClusterUsage, error) {
	return s.sumMember(ctx, "agent", agent, since)
}

// SumMemberReportedByTenantSince sums tenant's member-reported usage at or after since, by cluster.
func (s *Store) SumMemberReportedByTenantSince(ctx context.Context, tenant string, since time.Time) ([]ClusterUsage, error) {
	return s.sumMember(ctx, "tenant", tenant, since)
}

func (s *Store) sumMember(ctx context.Context, column, value string, since time.Time) ([]ClusterUsage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT cluster, cluster_operator,
			COALESCE(SUM(value) FILTER (WHERE meter = $3), 0), COALESCE(SUM(value) FILTER (WHERE meter = $4), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $5), 0), COALESCE(SUM(value) FILTER (WHERE meter = $6), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $7), 0), COALESCE(SUM(value) FILTER (WHERE meter = $9), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $10), 0), MAX(ts)
		FROM usage_events WHERE `+column+` = $1 AND ts >= $2 AND source = $8
		GROUP BY cluster, cluster_operator ORDER BY cluster`,
		value, since, string(MeterTokensIn), string(MeterTokensOut), string(MeterUSDCost), string(MeterSandboxSeconds),
		string(MeterA2ACalls), string(SourceMember), string(MeterVendorRequests), string(MeterVendorBytes))
	if err != nil {
		return nil, fmt.Errorf("summing member-reported usage for %s %q: %w", column, value, err)
	}
	defer func() { _ = rows.Close() }()
	var out []ClusterUsage
	for rows.Next() {
		var c ClusterUsage
		var tokensIn, tokensOut, sandbox, calls, vendorRequests, vendorBytes float64
		if err := rows.Scan(&c.Cluster, &c.Operator, &tokensIn, &tokensOut, &c.USDCost, &sandbox, &calls, &vendorRequests, &vendorBytes,
			&c.LastEventTime); err != nil {
			return nil, fmt.Errorf("scanning member-reported usage: %w", err)
		}
		c.TokensIn, c.TokensOut, c.SandboxSeconds, c.A2ACalls = int64(tokensIn), int64(tokensOut), int64(sandbox), int64(calls)
		c.VendorRequests, c.VendorBytes = int64(vendorRequests), int64(vendorBytes)
		out = append(out, c)
	}
	return out, rows.Err()
}

// memberSettleSQL is how long after its hour starts a member row stays out of the billing outbox
// (ListUnexported): the hour, then ten minutes for the member's last report of it (it reports
// every minute) to land.
const memberSettleSQL = "70 minutes"
