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
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails"
	"github.com/intutic/agent-idp/pkg/memory"
	"github.com/intutic/agent-idp/pkg/memory/embedding"
	"github.com/intutic/agent-idp/pkg/memory/kaitorag"
	"github.com/intutic/agent-idp/pkg/memory/milvus"
)

// identifierPattern is what a pgvector schema name (MemoryBinding.status.collection) may
// look like before it is interpolated into SQL — pkg/memory/pgvector generates and validates
// it the same way; this is the last line of defence, not the first.
var identifierPattern = regexp.MustCompile(`^[a-z0-9_]+$`)

// memoryPayload is the JSON document persisted next to the vector. Text only: the vector is
// its own column/field, never inside the payload.
type memoryPayload struct {
	Text string `json:"text"`
}

// backend is one binding's storage: pgvector (a schema in Postgres) or milvus (a collection).
// A vector is passed on write and search when the binding has an embedder; a nil vector means
// the binding embeds nothing and search is a text match.
type backend interface {
	write(ctx context.Context, id string, vector []float32, payload []byte) error
	read(ctx context.Context, id string) ([]byte, bool, error)
	search(ctx context.Context, query string, vector []float32, limit int) ([]hit, error)
	close()
}

// hit is one search result before the payload is decoded.
type hit struct {
	id      string
	payload []byte
}

// bindingConn is what memoryStore caches per MemoryBinding: its backend and, when the
// binding embeds, its embedding client. Rebuilt when the MemoryBinding's UID changes (a
// binding deleted and recreated under the same name has a new collection and credential).
type bindingConn struct {
	backend  backend
	embedder *embedding.Client
	uid      types.UID
}

type memoryStore struct {
	client client.Client

	mu    sync.Mutex
	conns map[string]*bindingConn
}

func (s *memoryStore) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		c.backend.close()
	}
}

// resolve returns the MemoryBinding and its (cached) backend, opening it from the binding's
// own credential Secret on first use. Everything memory-mcp needs — the provider, the
// backend credential, the embedding endpoint/model/key — is in that one Secret, projected by
// the operator (pkg/memory.WithEmbedding), so memory-mcp never reads a MemoryClass or an
// admin namespace's Secrets.
func (s *memoryStore) resolve(ctx context.Context, namespace, binding string) (*platformv1beta1.MemoryBinding, *bindingConn, error) {
	mb := &platformv1beta1.MemoryBinding{}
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
		c.backend.close()
		delete(s.conns, key)
	}

	secret := &corev1.Secret{}
	if err := s.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: mb.Status.CredentialSecret}, secret); err != nil {
		return nil, nil, fmt.Errorf("resolving credential Secret %s/%s: %w", namespace, mb.Status.CredentialSecret, err)
	}
	conn, err := openBinding(ctx, mb, secret.Data)
	if err != nil {
		return nil, nil, err
	}
	s.conns[key] = conn
	return mb, conn, nil
}

// openBinding builds a binding's backend and embedder from its credential Secret. The
// provider comes from the Secret first (every provisioner writes it), then status.provider,
// and defaults to pgvector for a binding provisioned before either existed.
func openBinding(ctx context.Context, mb *platformv1beta1.MemoryBinding, data map[string][]byte) (*bindingConn, error) {
	provider := string(data[memory.CredentialKeyProvider])
	if provider == "" {
		provider = mb.Status.Provider
	}
	if provider == "" {
		provider = platformv1beta1.MemoryProviderPgvector
	}
	conn := &bindingConn{uid: mb.UID}
	if endpoint, model := string(data[memory.CredentialKeyEmbeddingEndpoint]), string(data[memory.CredentialKeyEmbeddingModel]); endpoint != "" && model != "" {
		dim, _ := strconv.Atoi(string(data[memory.CredentialKeyEmbeddingDimension]))
		conn.embedder = &embedding.Client{Endpoint: endpoint, Model: model, APIKey: string(data[memory.CredentialKeyEmbeddingAPIKey]), Dimension: dim}
	}
	switch provider {
	case platformv1beta1.MemoryProviderPgvector:
		dsn := string(data["dsn"])
		if dsn == "" {
			return nil, fmt.Errorf("credential Secret %s/%s has no %q key", mb.Namespace, mb.Status.CredentialSecret, "dsn")
		}
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			return nil, fmt.Errorf("opening connection for %s/%s: %w", mb.Namespace, mb.Name, err)
		}
		if err := db.PingContext(ctx); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("pinging connection for %s/%s: %w", mb.Namespace, mb.Name, err)
		}
		conn.backend = &pgvectorBackend{db: db, schema: mb.Status.Collection}
	case platformv1beta1.MemoryProviderMilvus:
		for _, k := range []string{milvus.CredentialKeyURI, milvus.CredentialKeyUsername, milvus.CredentialKeyPassword, milvus.CredentialKeyCollection} {
			if len(data[k]) == 0 {
				return nil, fmt.Errorf("credential Secret %s/%s has no %q key", mb.Namespace, mb.Status.CredentialSecret, k)
			}
		}
		conn.backend = &milvusBackend{
			client: &milvus.Client{URI: string(data[milvus.CredentialKeyURI]), Username: string(data[milvus.CredentialKeyUsername]),
				Password: string(data[milvus.CredentialKeyPassword]), Database: string(data[milvus.CredentialKeyDatabase])},
			collection: string(data[milvus.CredentialKeyCollection]),
		}
	case platformv1beta1.MemoryProviderKaitoRAG:
		for _, k := range []string{kaitorag.CredentialKeyURL, kaitorag.CredentialKeyIndex} {
			if len(data[k]) == 0 {
				return nil, fmt.Errorf("credential Secret %s/%s has no %q key", mb.Namespace, mb.Status.CredentialSecret, k)
			}
		}
		// The engine embeds; memory-mcp sends text (the credential carries the model for status only).
		conn.embedder = nil
		conn.backend = &kaitoBackend{
			client: &http.Client{Timeout: 60 * time.Second},
			base:   string(data[kaitorag.CredentialKeyURL]),
			index:  string(data[kaitorag.CredentialKeyIndex]),
		}
	default:
		return nil, fmt.Errorf("MemoryBinding %s/%s: memory-mcp has no backend for provider %q", mb.Namespace, mb.Name, provider)
	}
	return conn, nil
}

// embed returns the text's vector, or nil when the binding embeds nothing.
func (c *bindingConn) embed(ctx context.Context, text string) ([]float32, error) {
	if c.embedder == nil {
		return nil, nil
	}
	vectors, err := c.embedder.Embed(ctx, []string{text})
	if err != nil {
		return nil, fmt.Errorf("embedding: %w", err)
	}
	return vectors[0], nil
}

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
	// The redacted text is what gets embedded: a secret never reaches the embedding endpoint
	// either.
	vector, err := conn.embed(ctx, stored)
	if err != nil {
		return "", err
	}
	if err := conn.backend.write(ctx, id, vector, payload); err != nil {
		return "", fmt.Errorf("writing id %q: %w", id, err)
	}
	return stored, nil
}

func (s *memoryStore) read(ctx context.Context, namespace, binding, id string) (string, bool, error) {
	_, conn, err := s.resolve(ctx, namespace, binding)
	if err != nil {
		return "", false, err
	}
	raw, found, err := conn.backend.read(ctx, id)
	if err != nil {
		return "", false, fmt.Errorf("reading id %q: %w", id, err)
	}
	if !found {
		return "", false, nil
	}
	var payload memoryPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", false, fmt.Errorf("decoding payload for id %q: %w", id, err)
	}
	return payload.Text, true, nil
}

type searchResult struct {
	ID   string
	Text string
}

// search ranks by vector similarity when the binding embeds (the query is embedded the
// same way its memories were), else by text match, newest first.
func (s *memoryStore) search(ctx context.Context, namespace, binding, query string, limit int) ([]searchResult, error) {
	_, conn, err := s.resolve(ctx, namespace, binding)
	if err != nil {
		return nil, err
	}
	vector, err := conn.embed(ctx, query)
	if err != nil {
		return nil, err
	}
	hits, err := conn.backend.search(ctx, query, vector, limit)
	if err != nil {
		return nil, fmt.Errorf("searching: %w", err)
	}
	var out []searchResult
	for _, h := range hits {
		var payload memoryPayload
		if err := json.Unmarshal(h.payload, &payload); err != nil {
			continue
		}
		out = append(out, searchResult{ID: h.id, Text: payload.Text})
	}
	return out, nil
}

func (s *memoryStore) applyDLP(ctx context.Context, namespace, policyRef string, payload []byte) ([]byte, error) {
	gp := &platformv1beta1.GuardrailPolicy{}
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

// pgvectorBackend is one binding's Postgres schema (pkg/memory/pgvector's "vectors" table:
// id, embedding vector(dim), payload jsonb, created_at).
type pgvectorBackend struct {
	db     *sql.DB
	schema string
}

func (b *pgvectorBackend) close() { _ = b.db.Close() }

func (b *pgvectorBackend) write(ctx context.Context, id string, vector []float32, payload []byte) error {
	if vector == nil {
		_, err := b.db.ExecContext(ctx, fmt.Sprintf(
			`INSERT INTO %s.vectors (id, payload) VALUES ($1, $2::jsonb)
			 ON CONFLICT (id) DO UPDATE SET payload = EXCLUDED.payload, created_at = now()`,
			b.schema), id, string(payload))
		return err
	}
	_, err := b.db.ExecContext(ctx, fmt.Sprintf(
		`INSERT INTO %s.vectors (id, embedding, payload) VALUES ($1, $2::vector, $3::jsonb)
		 ON CONFLICT (id) DO UPDATE SET embedding = EXCLUDED.embedding, payload = EXCLUDED.payload, created_at = now()`,
		b.schema), id, vectorLiteral(vector), string(payload))
	return err
}

func (b *pgvectorBackend) read(ctx context.Context, id string) ([]byte, bool, error) {
	var raw string
	err := b.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT payload FROM %s.vectors WHERE id = $1`, b.schema), id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return []byte(raw), true, nil
}

func (b *pgvectorBackend) search(ctx context.Context, query string, vector []float32, limit int) ([]hit, error) {
	var rows *sql.Rows
	var err error
	if vector != nil {
		// Cosine distance, nearest first; rows written before the binding embedded (a NULL
		// vector) sort last.
		rows, err = b.db.QueryContext(ctx, fmt.Sprintf(
			`SELECT id, payload FROM %s.vectors ORDER BY embedding <=> $1::vector NULLS LAST, created_at DESC LIMIT $2`,
			b.schema), vectorLiteral(vector), limit)
	} else {
		rows, err = b.db.QueryContext(ctx, fmt.Sprintf(
			`SELECT id, payload FROM %s.vectors WHERE payload->>'text' ILIKE $1 ORDER BY created_at DESC LIMIT $2`,
			b.schema), "%"+query+"%", limit)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []hit
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		out = append(out, hit{id: id, payload: []byte(raw)})
	}
	return out, rows.Err()
}

// vectorLiteral renders a vector in pgvector's text input form, "[0.1,0.2,...]".
func vectorLiteral(v []float32) string {
	parts := make([]string, len(v))
	for i, f := range v {
		parts[i] = strconv.FormatFloat(float64(f), 'g', -1, 32)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// milvusBackend is one binding's Milvus collection, driven as the binding's own user.
type milvusBackend struct {
	client     *milvus.Client
	collection string
}

func (b *milvusBackend) close() {}

func (b *milvusBackend) write(ctx context.Context, id string, vector []float32, payload []byte) error {
	if vector == nil {
		return errors.New("a milvus MemoryClass needs embeddingEndpoint and embeddingModel: every row carries a vector")
	}
	return b.client.Upsert(ctx, b.collection, []milvus.Row{{ID: id, Embedding: vector, Payload: json.RawMessage(payload), CreatedAt: time.Now().Unix()}})
}

func (b *milvusBackend) read(ctx context.Context, id string) ([]byte, bool, error) {
	raw, found, err := b.client.Get(ctx, b.collection, id)
	return []byte(raw), found, err
}

func (b *milvusBackend) search(ctx context.Context, _ string, vector []float32, limit int) ([]hit, error) {
	if vector == nil {
		return nil, errors.New("a milvus MemoryClass needs embeddingEndpoint and embeddingModel: search is by vector")
	}
	hits, err := b.client.Search(ctx, b.collection, vector, limit)
	if err != nil {
		return nil, err
	}
	out := make([]hit, len(hits))
	for i, h := range hits {
		out[i] = hit{id: h.ID, payload: []byte(h.Payload)}
	}
	return out, nil
}

// kaitoBackend is one binding's index in its KAITO RAGEngine, spoken to over the engine's own
// HTTP API (no authentication — the engine's NetworkPolicy admits memory-mcp only). The engine
// embeds every document itself, so vectors are never passed; a memory's id travels as document
// metadata because the engine derives its own document ids from the text.
type kaitoBackend struct {
	client *http.Client
	base   string
	index  string
}

const kaitoMemoryIDKey = "memory_id"

func (b *kaitoBackend) close() {}

func (b *kaitoBackend) do(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(b.base, "/")+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("kaito-rag %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("kaito-rag %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(raw)))
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// kaitoDocument is the engine's Document: the memory's text plus its id in metadata.
type kaitoDocument struct {
	DocID    string            `json:"doc_id,omitempty"`
	Text     string            `json:"text"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

func (b *kaitoBackend) write(ctx context.Context, id string, _ []float32, payload []byte) error {
	var p memoryPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return fmt.Errorf("decoding payload: %w", err)
	}
	// A rewrite of the same id replaces the earlier document: the engine keys documents by
	// text, so the old one is deleted first.
	if old, found, err := b.lookup(ctx, id); err != nil {
		return err
	} else if found {
		deletePath := "/indexes/" + url.PathEscape(b.index) + "/documents/delete"
		if err := b.do(ctx, http.MethodPost, deletePath, map[string]any{"doc_ids": []string{old.DocID}}, nil); err != nil {
			return err
		}
	}
	return b.do(ctx, http.MethodPost, "/index", map[string]any{
		"index_name": b.index,
		"documents":  []kaitoDocument{{Text: p.Text, Metadata: map[string]string{kaitoMemoryIDKey: id}}},
	}, nil)
}

// lookup finds the document carrying a memory id; a missing index means nothing was written yet.
func (b *kaitoBackend) lookup(ctx context.Context, id string) (kaitoDocument, bool, error) {
	filter, _ := json.Marshal(map[string]string{kaitoMemoryIDKey: id})
	var out struct {
		Documents []kaitoDocument `json:"documents"`
	}
	path := "/indexes/" + url.PathEscape(b.index) + "/documents?limit=1&metadata_filter=" + url.QueryEscape(string(filter))
	if err := b.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		if strings.Contains(err.Error(), "404") {
			return kaitoDocument{}, false, nil
		}
		return kaitoDocument{}, false, err
	}
	if len(out.Documents) == 0 {
		return kaitoDocument{}, false, nil
	}
	return out.Documents[0], true, nil
}

func (b *kaitoBackend) read(ctx context.Context, id string) ([]byte, bool, error) {
	doc, found, err := b.lookup(ctx, id)
	if err != nil || !found {
		return nil, false, err
	}
	raw, err := json.Marshal(memoryPayload{Text: doc.Text})
	return raw, true, err
}

func (b *kaitoBackend) search(ctx context.Context, query string, _ []float32, limit int) ([]hit, error) {
	var out struct {
		Results []struct {
			Text     string            `json:"text"`
			Metadata map[string]string `json:"metadata"`
		} `json:"results"`
	}
	err := b.do(ctx, http.MethodPost, "/retrieve", map[string]any{"index_name": b.index, "query": query, "max_node_count": limit}, &out)
	if err != nil {
		if strings.Contains(err.Error(), "404") {
			return nil, nil
		}
		return nil, err
	}
	hits := make([]hit, 0, len(out.Results))
	for _, r := range out.Results {
		payload, err := json.Marshal(memoryPayload{Text: r.Text})
		if err != nil {
			continue
		}
		hits = append(hits, hit{id: r.Metadata[kaitoMemoryIDKey], payload: payload})
	}
	return hits, nil
}
