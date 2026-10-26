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
	"encoding/json"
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
ALTER TABLE usage_events ADD COLUMN IF NOT EXISTS exported_at TIMESTAMPTZ;
-- LiteLLM rows once recorded the tenant as its team id (tenant-<name>), every other meter as the
-- Tenant's name, so per-tenant totals missed sandbox_seconds and a2a_calls. One form, the name.
-- Run once (a tenant may itself be named tenant-...), and only on LiteLLM rows.
CREATE TABLE IF NOT EXISTS metering_migrations (name TEXT PRIMARY KEY);
WITH once AS (INSERT INTO metering_migrations VALUES ('tenant-name') ON CONFLICT DO NOTHING RETURNING name)
UPDATE usage_events SET tenant = substr(tenant, 8)
 WHERE EXISTS (SELECT 1 FROM once) AND source = 'litellm' AND tenant LIKE 'tenant-%';
CREATE INDEX IF NOT EXISTS usage_events_unexported_idx ON usage_events (ts) WHERE exported_at IS NULL;
-- A member-reported row (source member) names the FleetCluster that reported it and who runs it.
ALTER TABLE usage_events ADD COLUMN IF NOT EXISTS cluster TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_events ADD COLUMN IF NOT EXISTS cluster_operator TEXT NOT NULL DEFAULT '';
CREATE TABLE IF NOT EXISTS agent_anomalies (
	agent        TEXT NOT NULL,
	metric       TEXT NOT NULL,
	bucket_start TIMESTAMPTZ NOT NULL,
	value        DOUBLE PRECISION NOT NULL,
	baseline     DOUBLE PRECISION NOT NULL,
	stddev       DOUBLE PRECISION NOT NULL,
	zscore       DOUBLE PRECISION NOT NULL,
	detected_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (agent, metric, bucket_start)
);
ALTER TABLE agent_anomalies ADD COLUMN IF NOT EXISTS model TEXT NOT NULL DEFAULT 'ewma';
ALTER TABLE agent_anomalies ADD COLUMN IF NOT EXISTS attribution JSONB;
CREATE TABLE IF NOT EXISTS decision_logs (
	id        BIGSERIAL PRIMARY KEY,
	ts        TIMESTAMPTZ NOT NULL,
	tenant    TEXT NOT NULL DEFAULT '',
	agent     TEXT NOT NULL,
	session   TEXT NOT NULL DEFAULT '',
	source    TEXT NOT NULL,
	direction TEXT NOT NULL,
	rule      TEXT NOT NULL DEFAULT '',
	verdict   TEXT NOT NULL,
	reason    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS decision_logs_agent_ts_idx ON decision_logs (agent, ts);
ALTER TABLE decision_logs ADD COLUMN IF NOT EXISTS caller TEXT NOT NULL DEFAULT '';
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
		_ = db.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	if _, err := db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()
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
	// A2ACalls is how many A2A sends the gateway forwarded.
	A2ACalls int64
	// VendorRequests and VendorBytes are what a vendor-hosted model's egress gateway relayed to
	// the vendor. No session's: a vendor's requests carry none.
	VendorRequests int64
	VendorBytes    int64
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
// tokens_in/tokens_out/usd_cost from SourceLiteLLM, sandbox_seconds from SourceOperator,
// a2a_calls from SourceGateway, vendor_requests and vendor_bytes from SourceEgress.
// SourceGuardian rows are never summed here — audit-only, per the same authority table.
func (s *Store) SumByAgent(ctx context.Context, agent string) (AgentUsage, error) {
	return s.sum(ctx, "agent = $1", []any{agent}, fmt.Sprintf("agent %q", agent))
}

// SumBySession sums usage_events for one AgentSession (M16/D17 — see pkg/metering/mapper.go's
// attrKeySessionID doc for how the session column gets populated at all), under the
// identical source-authority restriction SumByAgent applies. session is empty for any
// UsageEvent whose originating request never carried a session identifier (e.g. a
// kagent-routed call made before this milestone's propagation wiring, or a harness that
// doesn't yet forward pkg/harness.SessionHeader) — callers must not pass an empty string
// expecting a meaningful rollup; that would sum every unattributed event across every
// agent, not one session's usage.
func (s *Store) SumBySession(ctx context.Context, session string) (AgentUsage, error) {
	return s.sum(ctx, "session = $1", []any{session}, fmt.Sprintf("session %q", session))
}

// SumByAgentSince sums usage_events for one agent restricted to events at or after since —
// the windowed counterpart to SumByAgent's all-time total, feeding trailing-window signals
// (e.g. a future risk-velocity computation: "how much has this agent spent in the last
// 24h" vs its lifetime total). Same source-authority restriction as SumByAgent.
func (s *Store) SumByAgentSince(ctx context.Context, agent string, since time.Time) (AgentUsage, error) {
	return s.sum(ctx, "agent = $1 AND ts >= $13", []any{agent, since}, fmt.Sprintf("agent %q since %s", agent, since.Format(time.RFC3339)))
}

// SumByTenantSince sums usage_events for one tenant at or after since — the tenant column
// is the LiteLLM team the agent's key belongs to (pkg/metering/mapper.go), so this is every
// agent of the tenant at once. Same source-authority restriction as SumByAgent. Read by the
// platform API (internal/apiserver) for the tenants view.
func (s *Store) SumByTenantSince(ctx context.Context, tenant string, since time.Time) (AgentUsage, error) {
	return s.sum(ctx, "tenant = $1 AND ts >= $13", []any{tenant, since}, fmt.Sprintf("tenant %q since %s", tenant, since.Format(time.RFC3339)))
}

// sum is SumByAgent/SumBySession/SumByAgentSince's shared query — whereClause names the
// scoping predicate over usage_events (referencing placeholder $1, and $13 for
// SumByAgentSince's extra "since" bound); scopeArgs supplies $1 followed by any further
// placeholders whereClause references; errContext names what was summed, for a readable
// wrapped error on scan failure.
func (s *Store) sum(ctx context.Context, whereClause string, scopeArgs []any, errContext string) (AgentUsage, error) {
	var u AgentUsage
	args := append(append([]any{}, scopeArgs[0]), string(MeterTokensIn), string(MeterTokensOut), string(MeterUSDCost), string(SourceLiteLLM),
		string(MeterSandboxSeconds), string(SourceOperator), string(MeterA2ACalls), string(SourceGateway),
		string(MeterVendorRequests), string(MeterVendorBytes), string(SourceEgress))
	args = append(args, scopeArgs[1:]...)
	row := s.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(value) FILTER (WHERE meter = $2 AND source = $5), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $3 AND source = $5), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $4 AND source = $5), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $6 AND source = $7), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $8 AND source = $9), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $10 AND source = $12), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $11 AND source = $12), 0),
			MAX(ts)
		FROM usage_events WHERE `+whereClause, args...)

	var tokensIn, tokensOut, usdCost, sandboxSeconds, a2aCalls, vendorRequests, vendorBytes float64
	var lastEventTime sql.NullTime
	if err := row.Scan(&tokensIn, &tokensOut, &usdCost, &sandboxSeconds, &a2aCalls, &vendorRequests, &vendorBytes, &lastEventTime); err != nil {
		return AgentUsage{}, fmt.Errorf("sum usage_events for %s: %w", errContext, err)
	}
	u.TokensIn = int64(tokensIn)
	u.TokensOut = int64(tokensOut)
	u.USDCost = usdCost
	u.SandboxSeconds = int64(sandboxSeconds)
	u.A2ACalls = int64(a2aCalls)
	u.VendorRequests, u.VendorBytes = int64(vendorRequests), int64(vendorBytes)
	if lastEventTime.Valid {
		u.LastEventTime = lastEventTime.Time
	}
	return u, nil
}

// DeleteOlderThan deletes agent's usage_events rows with ts < before, returning the number
// of rows removed — cmd/usage-ingest's M16/D17 retention sweep calls this once per agent
// per pass, using each agent's own resolved TelemetrySettings.RetentionDays as the cutoff.
// Unscoped by meter/source deliberately: retention is a storage/compliance control over the
// whole row, not the billing-authority-table distinction SumByAgent/SumBySession apply when
// reading — once a row is past its retention window every meter/source on it is gone alike.
func (s *Store) DeleteOlderThan(ctx context.Context, agent string, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM usage_events WHERE agent = $1 AND ts < $2`, agent, before)
	if err != nil {
		return 0, fmt.Errorf("deleting usage_events older than %s for agent %q: %w", before.Format(time.RFC3339), agent, err)
	}
	return res.RowsAffected()
}

// DeleteExportedOlderThan is DeleteOlderThan for an agent whose usage is exported to a billing
// system (TelemetrySettings.Billing): rows the billing system has not accepted yet stay,
// however old, so retention never loses a billable row — the outbox is drained first.
func (s *Store) DeleteExportedOlderThan(ctx context.Context, agent string, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM usage_events WHERE agent = $1 AND ts < $2 AND exported_at IS NOT NULL`, agent, before)
	if err != nil {
		return 0, fmt.Errorf("deleting exported usage_events older than %s for agent %q: %w", before.Format(time.RFC3339), agent, err)
	}
	return res.RowsAffected()
}

// ExportRow is one usage_events row awaiting export, with the primary key needed to mark it.
type ExportRow struct {
	UsageEvent
	// ClusterOperator is who runs the cluster that reported a member row (Platform, ThirdParty);
	// empty for every other source.
	ClusterOperator string
}

// ListUnexported returns up to limit rows of the given agents that no billing export has
// accepted yet, oldest first — the outbox the billing exporter drains (cmd/usage-ingest). A
// member-reported hour joins it only once settled (memberSettleSQL).
// Scoped to agents deliberately: rows of agents whose policy has no billing are not an
// outbox at all and must not crowd out the ones that are.
func (s *Store) ListUnexported(ctx context.Context, agents []string, limit int) ([]ExportRow, error) {
	if len(agents) == 0 || limit <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT idempotency_key, ts, tenant, agent, session, meter, value, source, trace_id, span_id, cluster_operator
		FROM usage_events
		WHERE exported_at IS NULL AND agent = ANY($1)
			AND NOT (source = '`+string(SourceMember)+`' AND ts > now() - interval '`+memberSettleSQL+`')
		ORDER BY ts
		LIMIT $2`, agents, limit)
	if err != nil {
		return nil, fmt.Errorf("listing unexported usage_events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ExportRow
	for rows.Next() {
		var r ExportRow
		var meter, source string
		if err := rows.Scan(&r.IdempotencyKey, &r.Timestamp, &r.Tenant, &r.Agent, &r.Session, &meter, &r.Value, &source, &r.TraceID, &r.SpanID,
			&r.ClusterOperator); err != nil {
			return nil, fmt.Errorf("scanning unexported usage_events: %w", err)
		}
		r.Meter, r.Source = Meter(meter), Source(source)
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkExported stamps exported_at on the given rows (matched by their primary key). Called
// only after the billing system accepted the batch, so a crash in between re-posts the
// batch under the same idempotency keys rather than losing it.
func (s *Store) MarkExported(ctx context.Context, rows []ExportRow, at time.Time) error {
	if len(rows) == 0 {
		return nil
	}
	keys := make([]string, len(rows))
	stamps := make([]time.Time, len(rows))
	for i, r := range rows {
		keys[i], stamps[i] = r.IdempotencyKey, r.Timestamp
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE usage_events SET exported_at = $1
		FROM unnest($2::text[], $3::timestamptz[]) AS k(idempotency_key, ts)
		WHERE usage_events.idempotency_key = k.idempotency_key AND usage_events.ts = k.ts`,
		at, keys, stamps)
	if err != nil {
		return fmt.Errorf("marking %d usage_events exported: %w", len(rows), err)
	}
	return nil
}

// CountUnexported counts an agent's rows no billing export has accepted yet.
func (s *Store) CountUnexported(ctx context.Context, agent string) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM usage_events WHERE agent = $1 AND exported_at IS NULL`, agent).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("counting unexported usage_events for %q: %w", agent, err)
	}
	return n, nil
}

// Bucket is one agent's billing-authoritative LiteLLM activity within one time bucket (M24).
type Bucket struct {
	Start  time.Time
	Calls  int64 // LLM calls: one tokens_in row per LiteLLM request
	Tokens float64
	USD    float64
	// TokensIn and TokensOut split Tokens, for the multivariate models' per-call sizes.
	TokensIn, TokensOut float64
}

// Buckets returns agent's per-width activity for [from, to), one entry per bucket that has
// rows, oldest first. Buckets are aligned to from, so callers can index missing (idle)
// buckets as zero. Restricted to SourceLiteLLM, like SumByAgent's token/cost sums.
func (s *Store) Buckets(ctx context.Context, agent string, from, to time.Time, width time.Duration) ([]Bucket, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT date_bin(make_interval(secs => $4), ts, $2::timestamptz) AS bucket,
			COUNT(*) FILTER (WHERE meter = $5),
			COALESCE(SUM(value) FILTER (WHERE meter IN ($5, $6)), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $7), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $5), 0),
			COALESCE(SUM(value) FILTER (WHERE meter = $6), 0)
		FROM usage_events
		WHERE agent = $1 AND ts >= $2 AND ts < $3 AND source = $8
		GROUP BY bucket ORDER BY bucket`,
		agent, from, to, width.Seconds(), string(MeterTokensIn), string(MeterTokensOut), string(MeterUSDCost), string(SourceLiteLLM))
	if err != nil {
		return nil, fmt.Errorf("bucketing usage_events for agent %q: %w", agent, err)
	}
	defer func() { _ = rows.Close() }()
	var out []Bucket
	for rows.Next() {
		var b Bucket
		if err := rows.Scan(&b.Start, &b.Calls, &b.Tokens, &b.USD, &b.TokensIn, &b.TokensOut); err != nil {
			return nil, fmt.Errorf("scanning bucket: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// Anomaly is one detected behavioral anomaly (M24): metric's value in the bucket starting at
// BucketStart deviated from the agent's baseline by Z standard deviations — or, for a
// multivariate model, Metric is the feature with the largest share of the score, Z is the
// score, and Attribution is every feature's share.
type Anomaly struct {
	Agent, Metric           string
	BucketStart             time.Time
	Value, Baseline, Std, Z float64
	// Model is the detector that judged (a pkg/analytics Model* name).
	Model       string
	Attribution map[string]float64
}

// RecordAnomaly stores a, reporting whether it is new. The (agent, metric, bucket) key makes
// re-detecting the same bucket on a later pass a no-op, so callers can alert exactly once.
func (s *Store) RecordAnomaly(ctx context.Context, a Anomaly) (bool, error) {
	var attribution []byte
	if a.Attribution != nil {
		var err error
		if attribution, err = json.Marshal(a.Attribution); err != nil {
			return false, err
		}
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_anomalies (agent, metric, bucket_start, value, baseline, stddev, zscore, model, attribution)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (agent, metric, bucket_start) DO NOTHING`,
		a.Agent, a.Metric, a.BucketStart, a.Value, a.Baseline, a.Std, a.Z, a.Model, attribution)
	if err != nil {
		return false, fmt.Errorf("insert agent_anomalies: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ListAnomaliesSince returns agent's anomalies since since, newest first, at most limit.
func (s *Store) ListAnomaliesSince(ctx context.Context, agent string, since time.Time, limit int) ([]Anomaly, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT metric, bucket_start, value, baseline, stddev, zscore, model, attribution
		FROM agent_anomalies WHERE agent = $1 AND bucket_start >= $2
		ORDER BY bucket_start DESC LIMIT $3`, agent, since, limit)
	if err != nil {
		return nil, fmt.Errorf("listing agent_anomalies for agent %q: %w", agent, err)
	}
	defer func() { _ = rows.Close() }()
	var out []Anomaly
	for rows.Next() {
		a := Anomaly{Agent: agent}
		var attribution []byte
		if err := rows.Scan(&a.Metric, &a.BucketStart, &a.Value, &a.Baseline, &a.Std, &a.Z, &a.Model, &attribution); err != nil {
			return nil, fmt.Errorf("scanning agent_anomalies: %w", err)
		}
		if attribution != nil {
			if err := json.Unmarshal(attribution, &a.Attribution); err != nil {
				return nil, fmt.Errorf("decoding agent_anomalies.attribution: %w", err)
			}
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CountAnomaliesSince counts agent's anomalous buckets since since (any metric).
func (s *Store) CountAnomaliesSince(ctx context.Context, agent string, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT bucket_start) FROM agent_anomalies WHERE agent = $1 AND bucket_start >= $2`,
		agent, since).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("counting agent_anomalies for agent %q: %w", agent, err)
	}
	return n, nil
}
