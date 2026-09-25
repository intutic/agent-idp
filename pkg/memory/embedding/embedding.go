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

// Package embedding is a minimal client for an OpenAI-compatible /embeddings endpoint — the
// platform's LiteLLM in the reference deployment, so the same virtual-key discipline covers
// embedding calls. memory-mcp embeds every write and every search query with it; the
// provisioners record the model and dimension on the MemoryBinding so a collection is never
// searched with vectors from a different space.
package embedding

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client calls one endpoint with one model.
type Client struct {
	// Endpoint is the OpenAI-compatible base URL (".../v1"); /embeddings is appended.
	Endpoint string
	Model    string
	// APIKey is sent as a bearer when set.
	APIKey string
	// Dimension, when positive, is checked against every returned vector.
	Dimension int
	// HTTP is the client; nil uses one with a 30 s timeout.
	HTTP *http.Client
}

type request struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type response struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Embed returns one vector per input, in input order.
func (c *Client) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(request{Model: c.Model, Input: inputs})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.Endpoint, "/")+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embedding request to %s: %w", c.Endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	var parsed response
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("embedding response from %s is not JSON (%d): %.200s", c.Endpoint, resp.StatusCode, raw)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("%.200s", raw)
		if parsed.Error != nil {
			msg = parsed.Error.Message
		}
		return nil, fmt.Errorf("embedding endpoint %s answered %d: %s", c.Endpoint, resp.StatusCode, msg)
	}
	if len(parsed.Data) != len(inputs) {
		return nil, fmt.Errorf("embedding endpoint returned %d vectors for %d inputs", len(parsed.Data), len(inputs))
	}
	out := make([][]float32, len(inputs))
	for _, d := range parsed.Data {
		if d.Index < 0 || d.Index >= len(inputs) {
			return nil, fmt.Errorf("embedding endpoint returned index %d for %d inputs", d.Index, len(inputs))
		}
		if c.Dimension > 0 && len(d.Embedding) != c.Dimension {
			return nil, fmt.Errorf("embedding endpoint returned a %d-d vector; the collection is %d-d", len(d.Embedding), c.Dimension)
		}
		out[d.Index] = d.Embedding
	}
	return out, nil
}
