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

// presidioAnalyzeRequest/PresidioAnalyzeResult mirror Microsoft Presidio analyzer's real,
// stable REST contract (POST {analyzerURL}/analyze) — see
// https://microsoft.github.io/presidio/analyzer/ — not a contract this codebase invented.
type presidioAnalyzeRequest struct {
	Text     string   `json:"text"`
	Language string   `json:"language"`
	Entities []string `json:"entities,omitempty"`
}

type PresidioAnalyzeResult struct {
	EntityType string  `json:"entity_type"`
	Start      int     `json:"start"`
	End        int     `json:"end"`
	Score      float64 `json:"score"`
}

// presidioAnonymizeRequest/presidioAnonymizeResponse mirror the anonymizer's real REST
// contract (POST {anonymizerURL}/anonymize).
type presidioAnonymizeRequest struct {
	Text            string                  `json:"text"`
	AnalyzerResults []PresidioAnalyzeResult `json:"analyzer_results"`
}

type presidioAnonymizeResponse struct {
	Text string `json:"text"`
}

// presidioAnalyze calls a real Presidio analyzer deployment to detect PII entities in
// payload. Returns an empty, nil-error result for an empty AnalyzerURL (delegation not
// configured) — callers decide whether that's a config gap worth failing closed over, not
// this function.
func PresidioAnalyze(ctx context.Context, client *http.Client, cfg Config, payload []byte) ([]PresidioAnalyzeResult, error) {
	if cfg.Presidio.AnalyzerURL == "" {
		return nil, nil
	}
	reqBody, err := json.Marshal(presidioAnalyzeRequest{Text: string(payload), Language: "en", Entities: cfg.Presidio.Entities})
	if err != nil {
		return nil, fmt.Errorf("marshaling presidio analyze request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Presidio.AnalyzerURL+"/analyze", bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("building presidio analyze request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling presidio analyzer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("presidio analyzer returned status %d: %s", resp.StatusCode, body)
	}

	var results []PresidioAnalyzeResult
	if err := json.NewDecoder(resp.Body).Decode(&results); err != nil {
		return nil, fmt.Errorf("decoding presidio analyze response: %w", err)
	}
	return results, nil
}

// presidioAnonymize calls a real Presidio anonymizer deployment to mask the PII spans
// results identifies in payload.
func PresidioAnonymize(ctx context.Context, client *http.Client, cfg Config, payload []byte, results []PresidioAnalyzeResult) ([]byte, error) {
	reqBody, err := json.Marshal(presidioAnonymizeRequest{Text: string(payload), AnalyzerResults: results})
	if err != nil {
		return nil, fmt.Errorf("marshaling presidio anonymize request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Presidio.AnonymizerURL+"/anonymize", bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("building presidio anonymize request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling presidio anonymizer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("presidio anonymizer returned status %d: %s", resp.StatusCode, body)
	}

	var out presidioAnonymizeResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decoding presidio anonymize response: %w", err)
	}
	return []byte(out.Text), nil
}
