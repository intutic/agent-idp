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

// Package milvus provisions and drives Milvus collections over its REST API v2
// (/v2/vectordb/...), verified live against milvusdb/milvus v2.6.24 on kind (2026-09-25), and
// against v2.6.25 and v3.0.2 by TestLive (2026-10-23):
// collections/create with indexParams, load, entities/insert|upsert|search|get|query,
// users/create, roles/create, roles/grant_privilege_v2 (CollectionReadWrite on one
// collection), users/grant_role; a user so granted searching another collection is answered
// code 65535 "PermissionDenied". No SDK: the surface this package needs is a dozen JSON posts,
// and Milvus's Go client would add its own gRPC dependency tree to the operator and memory-mcp.
//
// Authentication is Milvus's own: "Authorization: Bearer <user>:<password>".
package milvus

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Client talks to one Milvus endpoint as one user.
type Client struct {
	// URI is the REST base URL, e.g. http://milvus.agentidp-system.svc.cluster.local:19530.
	URI      string
	Username string
	Password string
	// Database is the Milvus database collections live in ("default" when empty).
	Database string
	// HTTP is the client; nil uses one with a 30 s timeout.
	HTTP *http.Client
}

// codePermissionDenied is Milvus's REST code for a privilege check that failed;
// codeUnauthenticated is its code for a bad or missing credential.
const (
	codePermissionDenied = 65535
	codeUnauthenticated  = 1800
)

// Error is a Milvus REST error (a non-zero "code" in a 200 reply, or a non-2xx status).
type Error struct {
	Code    int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("milvus: code %d: %s", e.Code, e.Message) }

// IsPermissionDenied reports a Milvus privilege refusal.
func IsPermissionDenied(err error) bool {
	var me *Error
	if !asError(err, &me) {
		return false
	}
	return me.Code == codePermissionDenied || me.Code == codeUnauthenticated || strings.Contains(me.Message, "PermissionDenied")
}

func asError(err error, target **Error) bool {
	for err != nil {
		if e, ok := err.(*Error); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func (c *Client) database() string {
	if c.Database != "" {
		return c.Database
	}
	return "default"
}

// post sends body to /v2/vectordb/<path> and decodes "data" into out (when non-nil).
func (c *Client) post(ctx context.Context, path string, body map[string]any, out any) error {
	if body == nil {
		body = map[string]any{}
	}
	if _, ok := body["dbName"]; !ok && path != "users/create" && path != "roles/create" && path != "users/grant_role" &&
		path != "users/drop" && path != "roles/drop" && path != "users/describe" && path != "roles/describe" {
		body["dbName"] = c.database()
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.URI, "/")+"/v2/vectordb/"+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.Username+":"+c.Password)
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("milvus %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	var envelope struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(reply, &envelope); err != nil {
		return &Error{Code: resp.StatusCode, Message: fmt.Sprintf("%s: non-JSON reply %d: %.200s", path, resp.StatusCode, reply)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || envelope.Code != 0 {
		code := envelope.Code
		if code == 0 {
			code = resp.StatusCode
		}
		return &Error{Code: code, Message: path + ": " + envelope.Message}
	}
	if out != nil && len(envelope.Data) > 0 {
		if err := json.Unmarshal(envelope.Data, out); err != nil {
			return fmt.Errorf("milvus %s: decoding data: %w", path, err)
		}
	}
	return nil
}

// Field names of every collection this package creates.
const (
	FieldID        = "id"
	FieldEmbedding = "embedding"
	FieldPayload   = "payload"
	FieldCreatedAt = "created_at"
)

// CreateCollection creates (idempotently) a collection with a VarChar primary key, a
// FloatVector of dim under a COSINE AUTOINDEX, a JSON payload and an Int64 created_at, and
// loads it so it can be searched.
func (c *Client) CreateCollection(ctx context.Context, name string, dim int32) error {
	var has struct {
		Has bool `json:"has"`
	}
	if err := c.post(ctx, "collections/has", map[string]any{"collectionName": name}, &has); err != nil {
		return err
	}
	if !has.Has {
		err := c.post(ctx, "collections/create", map[string]any{
			"collectionName": name,
			"schema": map[string]any{
				"autoId":             false,
				"enableDynamicField": false,
				"fields": []map[string]any{
					{"fieldName": FieldID, "dataType": "VarChar", "isPrimary": true, "elementTypeParams": map[string]any{"max_length": "512"}},
					{"fieldName": FieldEmbedding, "dataType": "FloatVector", "elementTypeParams": map[string]any{"dim": fmt.Sprint(dim)}},
					{"fieldName": FieldPayload, "dataType": "JSON"},
					{"fieldName": FieldCreatedAt, "dataType": "Int64"},
				},
			},
			"indexParams": []map[string]any{
				{"fieldName": FieldEmbedding, "indexName": FieldEmbedding + "_idx", "metricType": "COSINE", "params": map[string]any{"index_type": "AUTOINDEX"}},
			},
		}, nil)
		if err != nil {
			return err
		}
	}
	return c.post(ctx, "collections/load", map[string]any{"collectionName": name}, nil)
}

// DropCollection removes a collection; a missing one is not an error.
func (c *Client) DropCollection(ctx context.Context, name string) error {
	return c.post(ctx, "collections/drop", map[string]any{"collectionName": name}, nil)
}

// RowCount counts a collection's entities with a Strong-consistency count(*) query (stats lag
// behind inserts until a flush; the query does not).
func (c *Client) RowCount(ctx context.Context, name string) (int64, error) {
	var rows []map[string]any
	if err := c.post(ctx, "entities/query", map[string]any{
		"collectionName": name, "filter": "", "outputFields": []string{"count(*)"}, "consistencyLevel": "Strong",
	}, &rows); err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	switch v := rows[0]["count(*)"].(type) {
	case float64:
		return int64(v), nil
	case string:
		var n int64
		_, err := fmt.Sscan(v, &n)
		return n, err
	}
	return 0, nil
}

// Row is one entity as memory-mcp stores it.
type Row struct {
	ID        string
	Embedding []float32
	Payload   json.RawMessage
	CreatedAt int64
}

// Upsert writes rows, replacing existing ids.
func (c *Client) Upsert(ctx context.Context, collection string, rows []Row) error {
	data := make([]map[string]any, len(rows))
	for i, r := range rows {
		data[i] = map[string]any{FieldID: r.ID, FieldEmbedding: r.Embedding, FieldPayload: r.Payload, FieldCreatedAt: r.CreatedAt}
	}
	return c.post(ctx, "entities/upsert", map[string]any{"collectionName": collection, "data": data}, nil)
}

// Get returns the payload of one id; found=false when absent. A Strong-consistency query, not
// entities/get: found live, get right after an upsert from another session answers empty for
// a couple of seconds (Milvus's default Bounded consistency), which memory_read must not.
func (c *Client) Get(ctx context.Context, collection, id string) (json.RawMessage, bool, error) {
	var rows []struct {
		ID      string          `json:"id"`
		Payload json.RawMessage `json:"payload"`
	}
	body := map[string]any{"collectionName": collection, "filter": FieldID + " == " + quoteFilterString(id),
		"outputFields": []string{FieldPayload}, "limit": 1, "consistencyLevel": "Strong"}
	if err := c.post(ctx, "entities/query", body, &rows); err != nil {
		return nil, false, err
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	return payloadJSON(rows[0].Payload), true, nil
}

// Hit is one search result.
type Hit struct {
	ID       string
	Payload  json.RawMessage
	Distance float64
}

// Search returns the limit nearest rows to vector by cosine similarity, best first.
func (c *Client) Search(ctx context.Context, collection string, vector []float32, limit int) ([]Hit, error) {
	var rows []struct {
		ID       string          `json:"id"`
		Payload  json.RawMessage `json:"payload"`
		Distance float64         `json:"distance"`
	}
	if err := c.post(ctx, "entities/search", map[string]any{
		"collectionName": collection, "data": [][]float32{vector}, "annsField": FieldEmbedding, "limit": limit,
		"outputFields": []string{FieldPayload}, "consistencyLevel": "Strong",
	}, &rows); err != nil {
		return nil, err
	}
	out := make([]Hit, len(rows))
	for i, r := range rows {
		out[i] = Hit{ID: r.ID, Payload: payloadJSON(r.Payload), Distance: r.Distance}
	}
	return out, nil
}

// quoteFilterString renders s as a Milvus filter string literal (double quotes, backslash
// escapes), so an id cannot break out of the expression.
func quoteFilterString(s string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
	return `"` + escaped + `"`
}

// payloadJSON unwraps a JSON field that Milvus's REST layer returns as a JSON-encoded string.
func payloadJSON(raw json.RawMessage) json.RawMessage {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return json.RawMessage(s)
	}
	return raw
}

// EnsureUser creates user with password and a role granting read/write on exactly collection,
// then binds them. An existing user of that name (a re-provisioned binding) is dropped and
// recreated: Milvus rotates a password only against the old one, which nobody has any more.
func (c *Client) EnsureUser(ctx context.Context, user, password, role, collection string) error {
	var users []string
	if err := c.post(ctx, "users/list", map[string]any{}, &users); err != nil {
		return err
	}
	if contains(users, user) {
		if err := c.post(ctx, "users/drop", map[string]any{"userName": user}, nil); err != nil {
			return err
		}
	}
	if err := c.post(ctx, "users/create", map[string]any{"userName": user, "password": password}, nil); err != nil {
		return err
	}
	var roles []string
	if err := c.post(ctx, "roles/list", map[string]any{}, &roles); err != nil {
		return err
	}
	if !contains(roles, role) {
		if err := c.post(ctx, "roles/create", map[string]any{"roleName": role}, nil); err != nil {
			return err
		}
	}
	if err := c.post(ctx, "roles/grant_privilege_v2", map[string]any{
		"roleName": role, "privilege": "CollectionReadWrite", "collectionName": collection, "dbName": c.database(),
	}, nil); err != nil {
		return err
	}
	return c.post(ctx, "users/grant_role", map[string]any{"userName": user, "roleName": role}, nil)
}

// DropUser removes the user and role of a binding (revoking the role's grant first, as Milvus
// requires before a role may be dropped). Missing objects are not errors.
func (c *Client) DropUser(ctx context.Context, user, role, collection string) error {
	_ = c.post(ctx, "roles/revoke_privilege_v2", map[string]any{
		"roleName": role, "privilege": "CollectionReadWrite", "collectionName": collection, "dbName": c.database(),
	}, nil)
	_ = c.post(ctx, "users/revoke_role", map[string]any{"userName": user, "roleName": role}, nil)
	if err := c.post(ctx, "users/drop", map[string]any{"userName": user}, nil); err != nil && !isNotFound(err) {
		return err
	}
	if err := c.post(ctx, "roles/drop", map[string]any{"roleName": role}, nil); err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

func isNotFound(err error) bool {
	var me *Error
	return asError(err, &me) && (strings.Contains(me.Message, "not found") || strings.Contains(me.Message, "not exist"))
}

func contains(list []string, want string) bool { return slices.Contains(list, want) }
