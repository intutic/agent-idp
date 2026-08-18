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

package intuticshim

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// nemoDetectRequest/nemoDetectResponse are nemo-shim's own (first-party) wire contract —
// see images/nemo-shim and pkg/guardrails/nemoshim's package doc for why this is a
// documented heuristic stand-in rather than a deployment of the real NVIDIA NeMo
// Guardrails project.
type nemoDetectRequest struct {
	Text string `json:"text"`
}

type nemoDetectResponse struct {
	Detected bool    `json:"detected"`
	Score    float64 `json:"score"`
	Rule     string  `json:"rule,omitempty"`
}

// nemoDetect calls nemo-shim to check payload for prompt-injection patterns. Returns a
// zero-value, nil-error result for an empty ShimURL (delegation not configured).
func nemoDetect(ctx context.Context, client *http.Client, cfg Config, payload []byte) (nemoDetectResponse, error) {
	if cfg.Nemo.ShimURL == "" {
		return nemoDetectResponse{}, nil
	}
	reqBody, err := json.Marshal(nemoDetectRequest{Text: string(payload)})
	if err != nil {
		return nemoDetectResponse{}, fmt.Errorf("marshaling nemo-shim detect request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Nemo.ShimURL+"/detect", bytes.NewReader(reqBody))
	if err != nil {
		return nemoDetectResponse{}, fmt.Errorf("building nemo-shim detect request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nemoDetectResponse{}, fmt.Errorf("calling nemo-shim: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nemoDetectResponse{}, fmt.Errorf("nemo-shim returned status %d: %s", resp.StatusCode, body)
	}

	var out nemoDetectResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nemoDetectResponse{}, fmt.Errorf("decoding nemo-shim response: %w", err)
	}
	return out, nil
}
