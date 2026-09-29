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
	"time"

	"github.com/intutic/agent-idp/pkg/metering/decisionlog"
)

// InsertDecision appends one guardrail decision to decision_logs. Append-only, no
// idempotency key: a decision is an observation of one evaluation, and the sink that posts
// it does not retry, so a redelivered record cannot occur the way a redelivered span can.
func (s *Store) InsertDecision(ctx context.Context, e decisionlog.Event) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO decision_logs (ts, tenant, agent, session, caller, source, direction, rule, verdict, reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		e.Timestamp, e.Tenant, e.Agent, e.Session, e.Caller, e.Source, e.Direction, e.Rule, e.Verdict, e.Reason)
	if err != nil {
		return fmt.Errorf("insert decision_logs: %w", err)
	}
	return nil
}

// ListDecisions returns agent's decisions since the given time, newest first, at most limit.
func (s *Store) ListDecisions(ctx context.Context, agent string, since time.Time, limit int) ([]decisionlog.Event, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ts, tenant, agent, session, caller, source, direction, rule, verdict, reason
		FROM decision_logs WHERE agent = $1 AND ts >= $2
		ORDER BY ts DESC LIMIT $3`, agent, since, limit)
	if err != nil {
		return nil, fmt.Errorf("list decision_logs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []decisionlog.Event
	for rows.Next() {
		var e decisionlog.Event
		if err := rows.Scan(&e.Timestamp, &e.Tenant, &e.Agent, &e.Session, &e.Caller, &e.Source, &e.Direction, &e.Rule, &e.Verdict, &e.Reason); err != nil {
			return nil, fmt.Errorf("scan decision_logs: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// BlockVerdicts are the decisions that stopped a request or response outright.
var BlockVerdicts = []string{"KILL", "HIJACK", "HOLD_DENIED"}

// BlockBucket is one time bucket's count of blocking decisions for an agent.
type BlockBucket struct {
	Start  time.Time
	Blocks int64
}

// BlockBuckets returns agent's per-width counts of BlockVerdicts for [from, to), one entry per
// bucket that has any, aligned to from like Buckets.
func (s *Store) BlockBuckets(ctx context.Context, agent string, from, to time.Time, width time.Duration) ([]BlockBucket, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT date_bin(make_interval(secs => $4), ts, $2::timestamptz) AS bucket, COUNT(*)
		FROM decision_logs
		WHERE agent = $1 AND ts >= $2 AND ts < $3 AND verdict = ANY($5)
		GROUP BY bucket ORDER BY bucket`, agent, from, to, width.Seconds(), BlockVerdicts)
	if err != nil {
		return nil, fmt.Errorf("bucketing decision_logs for agent %q: %w", agent, err)
	}
	defer func() { _ = rows.Close() }()
	var out []BlockBucket
	for rows.Next() {
		var b BlockBucket
		if err := rows.Scan(&b.Start, &b.Blocks); err != nil {
			return nil, fmt.Errorf("scanning decision bucket: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// DeleteDecisionsOlderThan applies an agent's retention window to its decisions — the same
// sweep and the same RetentionDays as usage_events (cmd/usage-ingest).
func (s *Store) DeleteDecisionsOlderThan(ctx context.Context, agent string, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM decision_logs WHERE agent = $1 AND ts < $2`, agent, before)
	if err != nil {
		return 0, fmt.Errorf("deleting decision_logs older than %s for agent %q: %w", before.Format(time.RFC3339), agent, err)
	}
	return res.RowsAffected()
}
