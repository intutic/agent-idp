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

// Package utcp reads a Universal Tool Calling Protocol manual — the JSON document a tool
// provider publishes describing its tools and how to call them directly (no MCP server in
// between). Row 7 (M13b) binds such a provider to an agent: ToolBinding.spec.utcp.manualURL
// names the manual, the operator fetches and validates it, records the tool names on the
// binding, and hands the harness TOOL_<NAME>_URL (the manual), TOOL_<NAME>_TOKEN and
// TOOL_<NAME>_PROTOCOL=utcp; the harness reads the manual itself and calls the tools as the
// manual says.
//
// Only HTTP call templates are accepted: that is the template every provider publishes
// and the one a harness in a sandbox can honour under network policy; a manual whose tools
// need another transport is refused, with the transport named.
package utcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Manual is the subset of a UTCP manual this platform reads.
type Manual struct {
	UTCPVersion   string `json:"utcp_version"`
	ManualVersion string `json:"manual_version"`
	Tools         []Tool `json:"tools"`
}

// Tool is one manual entry.
type Tool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	Inputs       json.RawMessage `json:"inputs,omitempty"`
	Outputs      json.RawMessage `json:"outputs,omitempty"`
	Tags         []string        `json:"tags,omitempty"`
	CallTemplate CallTemplate    `json:"tool_call_template"`
}

// CallTemplate is how a tool is invoked; only http is accepted.
type CallTemplate struct {
	Type        string `json:"call_template_type"`
	URL         string `json:"url"`
	HTTPMethod  string `json:"http_method"`
	ContentType string `json:"content_type,omitempty"`
}

// callTemplateHTTP is the one call template type accepted.
const callTemplateHTTP = "http"

// maxManualBytes caps a manual document.
const maxManualBytes = 4 << 20

// Fetch downloads and validates the manual at url. token, when set, is sent as a bearer
// (some providers serve their manual behind the same credential as their tools).
func Fetch(ctx context.Context, client *http.Client, url, token string) (*Manual, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching UTCP manual %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("fetching UTCP manual %s: %s", url, resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxManualBytes))
	if err != nil {
		return nil, fmt.Errorf("reading UTCP manual %s: %w", url, err)
	}
	return Parse(raw)
}

// Parse decodes and validates a manual document.
func Parse(raw []byte) (*Manual, error) {
	var m Manual
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("UTCP manual is not JSON: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Validate checks what a binding needs: a version, at least one tool, unique tool names,
// and an http call template with a URL and method on every tool.
func (m *Manual) Validate() error {
	if m.UTCPVersion == "" {
		return fmt.Errorf("UTCP manual has no utcp_version")
	}
	if len(m.Tools) == 0 {
		return fmt.Errorf("UTCP manual declares no tools")
	}
	seen := map[string]bool{}
	for i, t := range m.Tools {
		if t.Name == "" {
			return fmt.Errorf("UTCP manual tool %d has no name", i)
		}
		if seen[t.Name] {
			return fmt.Errorf("UTCP manual declares tool %q twice", t.Name)
		}
		seen[t.Name] = true
		ct := t.CallTemplate
		if ct.Type != callTemplateHTTP {
			return fmt.Errorf("UTCP manual tool %q uses call template %q; only http is supported", t.Name, ct.Type)
		}
		if !strings.HasPrefix(ct.URL, "http://") && !strings.HasPrefix(ct.URL, "https://") {
			return fmt.Errorf("UTCP manual tool %q has no http(s) url in its call template", t.Name)
		}
		if ct.HTTPMethod == "" {
			return fmt.Errorf("UTCP manual tool %q has no http_method in its call template", t.Name)
		}
	}
	return nil
}

// ToolNames lists the manual's tools in declaration order.
func (m *Manual) ToolNames() []string {
	names := make([]string, len(m.Tools))
	for i, t := range m.Tools {
		names[i] = t.Name
	}
	return names
}
