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

// Package litellm is a typed client for the subset of LiteLLM proxy's management API
// routersync needs (M7): team and virtual-key lifecycle. Every request/response shape here
// was verified empirically against a live LiteLLM v1.97.0 proxy (kind, Aug 2026) — the
// public docs are incomplete on several points this package depends on, corrected here:
//
//   - POST /team/new is NOT idempotent on team_alias: calling it twice with the same alias
//     silently creates two teams with different, randomly generated team_ids. There is no
//     alias-uniqueness check server-side. Idempotent team management instead relies on
//     TeamBase.team_id being client-settable: pass a deterministic ID (see TeamID) and use
//     GET /team/info?team_id=<id> to check existence before deciding create vs update.
//   - POST /key/generate IS idempotent on key_alias, but not silently: a duplicate alias
//     returns HTTP 400 {"error":{"type":"bad_request_error","param":"key_alias",...}} and
//     LiteLLM logs it as an ERROR. POST /key/update accepts key_alias alone (no key value) to
//     identify the key to update, and answers 404 "Key not found" for an unknown alias, so
//     EnsureKey updates first and generates only on that 404: no failed generate per reconcile,
//     and no need to read back or store the alias->key mapping anywhere except the single k8s
//     Secret write on first creation.
//   - Budget-exceeded responses are {"type":"budget_exceeded"}, HTTP 429 up to v1.97.0 and 422
//     by v1.104.2 (found by M35b, 2026-10-23); never 402, as an earlier draft of the
//     implementation plan assumed. Nothing here branches on the status.
//   - GET /team/info returns 404 {"error":{"code":"404",...}} for an unknown team_id — a
//     normal, expected response this client treats as "not found", not a transport error.
package litellm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client is a typed LiteLLM proxy management-API client, authenticated with the proxy's
// master key (every management route requires it).
type Client struct {
	BaseURL    string
	MasterKey  string
	HTTPClient *http.Client
}

// NewClient builds a Client. httpClient may be nil, in which case a client with a
// conservative default timeout is used — management-API calls are small, synchronous
// reconcile-path requests and must not hang a reconciler indefinitely.
func NewClient(baseURL, masterKey string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), MasterKey: masterKey, HTTPClient: httpClient}
}

// APIError wraps a non-2xx LiteLLM management-API response.
type APIError struct {
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("litellm: unexpected status %d: %s", e.StatusCode, e.Body)
}

// IsNotFound reports whether err is the 404 LiteLLM returns for an unknown team/key.
func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// IsAlreadyExists reports whether err is the 400 LiteLLM returns for a duplicate key_alias
// on POST /key/generate.
func IsAlreadyExists(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest &&
		strings.Contains(apiErr.Body, "already exists")
}

// do issues an HTTP request against path with the given method/body (body may be nil for
// GET), decoding a 2xx JSON response into out (which may be nil to discard the body).
// Non-2xx responses become *APIError so callers can pattern-match with IsNotFound/
// IsAlreadyExists instead of parsing status codes themselves.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var reqBody io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encoding request body: %w", err)
		}
		reqBody = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reqBody)
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.MasterKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("calling %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading response from %s %s: %w", method, path, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{StatusCode: resp.StatusCode, Body: string(respBody)}
	}
	if out == nil || len(respBody) == 0 {
		return nil
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("decoding response from %s %s: %w", method, path, err)
	}
	return nil
}
