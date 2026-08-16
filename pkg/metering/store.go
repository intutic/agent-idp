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
	"database/sql"
	"fmt"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
)

// schema is applied on every Store startup — CREATE TABLE/INDEX IF NOT EXISTS only, no
// migration framework: M9's scope is a single fixed schema, not schema evolution.
//
// No monthly partitioning here (unlike the plan's LLD §5 DDL) — this is a deliberate MVP
// simplification for a dev/e2e-scale table; partitioning is chart/prod-scale work that
// belongs with M11's Postgres consolidation, not this milestone.
const schema = `
CREATE TABLE IF NOT EXISTS usage_events (
	idempotency_key TEXT NOT NULL,
	ts              TIMESTAMPTZ NOT NULL,
	tenant          TEXT NOT NULL,
	agent           TEXT NOT NULL,
	session         TEXT NOT NULL DEFAULT '',
	meter           TEXT NOT NULL,
	value           DOUBLE PRECISION NOT NULL,
	source          TEXT NOT NULL,
	trace_id        TEXT NOT NULL DEFAULT '',
	span_id         TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (idempotency_key, ts)
);
CREATE INDEX IF NOT EXISTS usage_events_agent_meter_ts_idx ON usage_events (agent, meter, ts);
`

// Store persists UsageEvents to Postgres and answers the rollup queries the
// session-metering controller needs.
type Store struct {
	db *sql.DB
}

// Open connects to Postgres (a pgx "postgres://..." DSN) and ensures the schema exists.
func Open(ctx context.Context, dsn string) (*Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

// Insert writes one UsageEvent. ON CONFLICT DO NOTHING on the (idempotency_key, ts)
// primary key makes a redelivered span (Collector retry, at-least-once OTLP export) a
// silent no-op instead of a double count — see UsageEvent.IdempotencyKey's doc.
func (s *Store) Insert(ctx context.Context, e UsageEvent) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO usage_events (idempotency_key, ts, tenant, agent, session, meter, value, source, trace_id, span_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (idempotency_key, ts) DO NOTHING`,
		e.IdempotencyKey, e.Timestamp, e.Tenant, e.Agent, e.Session, string(e.Meter), e.Value, string(e.Source), e.TraceID, e.SpanID)
	if err != nil {
		return fmt.Errorf("insert usage_events: %w", err)
	}
	return nil
}

// AgentUsage is the summed billing-authoritative usage for one agent — what
// AgentSession.status.usage is rolled up from.
type AgentUsage struct {
	TokensIn       int64
	TokensOut      int64
	USDCost        float64
	SandboxSeconds int64
	// LastEventTime is the most recent event timestamp across ALL sources/meters for this
	// agent (unlike the sums above, not restricted to billing-authoritative sources) — it
	// feeds the ManagedAgent phase machine's Idle/Hibernated activity signal
	// (internal/controller's MeteringActivityProvider), where any recorded usage at all
	// counts as activity, not just the sources that count for billing. Zero if the agent
	// has no usage_events rows at all.
	LastEventTime time.Time
}

// SumByAgent sums usage_events for one agent, restricted to the sources this milestone's
// authority table (see the package doc) treats as billing-authoritative for each meter:
// tokens_in/tokens_out/usd_cost from SourceLiteLLM, sandbox_seconds from SourceOperator.
// SourceGuardian rows are never summed here — audit-only, per the same authority table.
func (s *Store) SumByAgent(ctx context.Context, agent string) (AgentUsage, error) {
	var u AgentUsage
	row := s.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(value) FILTER (WHERE meter = $2 AND source = $5), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $3 AND source = $5), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $4 AND source = $5), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $6 AND source = $7), 0),
			MAX(ts)
		FROM usage_events WHERE agent = $1`,
		agent, string(MeterTokensIn), string(MeterTokensOut), string(MeterUSDCost), string(SourceLiteLLM),
		string(MeterSandboxSeconds), string(SourceOperator))

	var tokensIn, tokensOut, usdCost, sandboxSeconds float64
	var lastEventTime sql.NullTime
	if err := row.Scan(&tokensIn, &tokensOut, &usdCost, &sandboxSeconds, &lastEventTime); err != nil {
		return AgentUsage{}, fmt.Errorf("sum usage_events for agent %q: %w", agent, err)
	}
	u.TokensIn = int64(tokensIn)
	u.TokensOut = int64(tokensOut)
	u.USDCost = usdCost
	u.SandboxSeconds = int64(sandboxSeconds)
	if lastEventTime.Valid {
		u.LastEventTime = lastEventTime.Time
	}
	return u, nil
}
