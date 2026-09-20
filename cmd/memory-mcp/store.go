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
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"sync"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/intutic/agent-idp/api/v1alpha1"
	"github.com/intutic/agent-idp/pkg/guardrails"
)

// identifierPattern re-validates a MemoryBinding's own status.collection before this binary
// ever interpolates it into a SQL string — defense in depth, not a trust boundary this
// binary relies on being the ONLY enforcement: MemoryBindingReconciler (in pkg/memory/
// pgvector) already generates and validates this value the identical way before ever
// writing it to status, but memory-mcp is a separately-deployed, separately-RBAC'd process
// with no reason to assume that invariant holds forever just because it holds today.
var identifierPattern = regexp.MustCompile(`^[a-z0-9_]+$`)

// pooledConn is one MemoryBinding's own cached, ready-to-use connection pool. uid pins it to
// the exact MemoryBinding object it was opened for — see memoryStore's doc.
type pooledConn struct {
	db     *sql.DB
	schema string
	uid    types.UID
}

// memoryStore resolves a (namespace, binding) pair to its own MemoryBinding, credential,
// and DLP policy, entirely from live cluster state — see this package's own doc for why
// that's this binary's one real Kubernetes dependency. Connections are cached per binding
// OBJECT, not per name: MemoryBindingReconciler's "provision once, never rotate" contract
// means one object's DSN never changes, but a binding deleted and recreated under the same
// namespace/name gets the same (hash-derived) schema and role names with a freshly created
// role — a pool still logged in as the dropped role then fails every query with "permission
// denied for schema" until this process restarts (found live re-running the M21 e2e gate,
// Sep 2026). A UID mismatch therefore closes and reopens the pool.
type memoryStore struct {
	client client.Client

	mu    sync.Mutex
	conns map[string]*pooledConn
}

func (s *memoryStore) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		_ = c.db.Close()
	}
}

// resolve returns mb and its own pooled connection, opening and caching a fresh one on
// first use. Returns an error (never a partial/zero connection) when mb hasn't finished
// provisioning yet — MemoryBindingReconciler's own Provisioned/CredentialReady conditions
// are the authority on readiness; this method just checks the two status fields that
// actually gate what it needs (collection, credentialSecret) rather than re-deriving
// condition logic that belongs to that controller alone.
func (s *memoryStore) resolve(ctx context.Context, namespace, binding string) (*platformv1alpha1.MemoryBinding, *pooledConn, error) {
	mb := &platformv1alpha1.MemoryBinding{}
	if err := s.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: binding}, mb); err != nil {
		return nil, nil, fmt.Errorf("resolving MemoryBinding %s/%s: %w", namespace, binding, err)
	}
	if mb.Status.Collection == "" || mb.Status.CredentialSecret == "" {
		return nil, nil, fmt.Errorf("MemoryBinding %s/%s has not finished provisioning yet", namespace, binding)
	}
	if !identifierPattern.MatchString(mb.Status.Collection) {
		return nil, nil, fmt.Errorf("MemoryBinding %s/%s status.collection %q contains unexpected characters", namespace, binding, mb.Status.Collection)
	}

	key := namespace + "/" + binding
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.conns[key]; ok {
		if c.uid == mb.UID {
			return mb, c, nil
		}
		_ = c.db.Close()
		delete(s.conns, key)
	}

	secret := &corev1.Secret{}
	if err := s.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: mb.Status.CredentialSecret}, secret); err != nil {
		return nil, nil, fmt.Errorf("resolving credential Secret %s/%s: %w", namespace, mb.Status.CredentialSecret, err)
	}
	dsn := string(secret.Data["dsn"])
	if dsn == "" {
		return nil, nil, fmt.Errorf("credential Secret %s/%s has no %q key", namespace, mb.Status.CredentialSecret, "dsn")
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("opening connection for %s/%s: %w", namespace, binding, err)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("pinging connection for %s/%s: %w", namespace, binding, err)
	}
	conn := &pooledConn{db: db, schema: mb.Status.Collection, uid: mb.UID}
	s.conns[key] = conn
	return mb, conn, nil
}

// memoryPayload is the JSON document persisted in the vectors table's own "payload" column.
// v1 carries plain text only — see this package's own doc on the deferred embedding
// integration.
type memoryPayload struct {
	Text string `json:"text"`
}

// write upserts one (id, text) row, running text through mb's own DLP policy first when one
// is configured. Returns the text actually persisted (post-redaction, when applicable) so
// the caller can report exactly what was stored, or an error — including a DLP block,
// which is reported as a plain error (the MCP tool response's own isError, not a distinct
// mechanism) since a blocked write has no partial result to describe.
func (s *memoryStore) write(ctx context.Context, namespace, binding, id, text string) (string, error) {
	mb, conn, err := s.resolve(ctx, namespace, binding)
	if err != nil {
		return "", err
	}

	stored := text
	if mb.Spec.DLPPolicyRef != "" {
		redacted, err := s.applyDLP(ctx, namespace, mb.Spec.DLPPolicyRef, []byte(text))
		if err != nil {
			return "", err
		}
		stored = string(redacted)
	}

	payload, err := json.Marshal(memoryPayload{Text: stored})
	if err != nil {
		return "", fmt.Errorf("encoding payload: %w", err)
	}
	_, err = conn.db.ExecContext(ctx, fmt.Sprintf(
		`INSERT INTO %s.vectors (id, payload) VALUES ($1, $2::jsonb)
		 ON CONFLICT (id) DO UPDATE SET payload = EXCLUDED.payload, created_at = now()`,
		conn.schema), id, string(payload))
	if err != nil {
		return "", fmt.Errorf("writing id %q: %w", id, err)
	}
	return stored, nil
}

// read returns one row's own stored text by id, or ("", false, nil) when no such row
// exists — not found is a normal outcome for a memory read, not an error.
func (s *memoryStore) read(ctx context.Context, namespace, binding, id string) (string, bool, error) {
	_, conn, err := s.resolve(ctx, namespace, binding)
	if err != nil {
		return "", false, err
	}

	var raw string
	err = conn.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT payload FROM %s.vectors WHERE id = $1`, conn.schema), id).Scan(&raw)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("reading id %q: %w", id, err)
	}
	var payload memoryPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return "", false, fmt.Errorf("decoding payload for id %q: %w", id, err)
	}
	return payload.Text, true, nil
}

// searchResult is one memory_search hit.
type searchResult struct {
	ID   string
	Text string
}

// search finds rows whose own text contains query (case-insensitive substring), most
// recently written first, capped at limit — the v1 stand-in for real vector similarity
// search (see this package's own doc: no embedding-generation integration exists yet, so
// there is nothing to run a real nearest-neighbor query against).
func (s *memoryStore) search(ctx context.Context, namespace, binding, query string, limit int) ([]searchResult, error) {
	_, conn, err := s.resolve(ctx, namespace, binding)
	if err != nil {
		return nil, err
	}

	rows, err := conn.db.QueryContext(ctx, fmt.Sprintf(
		`SELECT id, payload FROM %s.vectors WHERE payload->>'text' ILIKE $1 ORDER BY created_at DESC LIMIT $2`,
		conn.schema), "%"+query+"%", limit)
	if err != nil {
		return nil, fmt.Errorf("searching: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []searchResult
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, fmt.Errorf("scanning search result: %w", err)
		}
		var payload memoryPayload
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			continue
		}
		out = append(out, searchResult{ID: id, Text: payload.Text})
	}
	return out, rows.Err()
}

// applyDLP resolves policyRef (in namespace) and runs payload through its own registered
// guardrails.Provider — the same in-process, no-sidecar-round-trip Evaluate call
// intuticshim.Intutic already implements for exactly this kind of one-shot check (see that
// method's own doc). Returns the (possibly redacted) payload to persist, or an error for
// any verdict that isn't a safe "let it through" — Hijack/Kill/Hold all deny a persistent
// write; there is no human-approval flow for a raw memory write in this milestone, so HOLD
// fails closed here exactly like Hijack/Kill, matching Verdict.Allow()'s own "HOLD is not
// permitted" contract.
func (s *memoryStore) applyDLP(ctx context.Context, namespace, policyRef string, payload []byte) ([]byte, error) {
	gp := &platformv1alpha1.GuardrailPolicy{}
	if err := s.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: policyRef}, gp); err != nil {
		return nil, fmt.Errorf("resolving GuardrailPolicy %s/%s: %w", namespace, policyRef, err)
	}
	factory, ok := guardrails.Get(gp.Spec.Provider)
	if !ok {
		return nil, fmt.Errorf("no guardrails.Provider registered for %q", gp.Spec.Provider)
	}
	provider := factory()
	cfg, err := provider.MapPolicy(*gp)
	if err != nil {
		return nil, fmt.Errorf("mapping GuardrailPolicy %s/%s: %w", namespace, policyRef, err)
	}
	verdict, err := provider.Evaluate(ctx, guardrails.DirectionRequest, payload, cfg)
	if err != nil {
		return nil, fmt.Errorf("evaluating DLP policy %s/%s: %w", namespace, policyRef, err)
	}

	switch verdict.Action {
	case guardrails.ActionBypass:
		return payload, nil
	case guardrails.ActionEnhance:
		return verdict.Payload, nil
	default:
		return nil, fmt.Errorf("write blocked by DLP policy %q (%s)", policyRef, verdict.Reason)
	}
}
