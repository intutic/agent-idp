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

// Package otelconfig renders the OpenTelemetry Collector configuration the operator owns:
// the M9 metering pipeline (every span to usage-ingest, never sampled — usage_events is the
// billing-authoritative table) plus, per TelemetryPolicy, a collector-level per-agent export
// stream: agents whose policy exports to an external OTLP endpoint have their spans routed
// there as well, through a probabilistic sampler at the policy's samplingPercent.
//
// This is where D17's samplingPercent finally takes effect. Until 2026-09-24 nothing enforced
// it: cmd/usage-ingest deliberately refused to drop billing rows, and no export path existed,
// so the field was an honest no-op. Sampling the EXPORT copy at the collector keeps billing
// exact and lets a policy trim observability volume, which is the only place both hold.
//
// Shape (D17 rejected per-TENANT pipelines on the shared collector as fragile; this is not
// that): the routing connector keys on the span attribute LiteLLM stamps from the agent's own
// virtual key — one table row per exporting agent — and pipelines exist per distinct
// (endpoint, samplingPercent) pair, not per agent or tenant, so their number is bounded by the
// distinct export targets in the cluster, typically one or two. With no exporting agent the
// rendered config is exactly the static pipeline the chart used to ship.
//
// The collector does not hot-reload its file; the operator restarts it when the rendered
// hash changes (see internal/controller.TelemetryRenderReconciler). Spans in flight survive that:
// LiteLLM's exporter retries, and the collector's queue is file-backed.
package otelconfig

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// AgentAttribute is the span attribute the routing table matches on: LiteLLM flattens the
// calling virtual key's alias onto every span as metadata.user_api_key_alias, and the
// operator names each agent's key litellm.KeyAlias(namespace, name) — the same value that keys
// the telemetry-policies ConfigMap cmd/usage-ingest reads (pkg/metering/mapper.go).
const AgentAttribute = "metadata.user_api_key_alias"

// Static is the part of the configuration that does not come from any TelemetryPolicy.
type Static struct {
	// UsageIngestEndpoint is the otlphttp base URL of cmd/usage-ingest (http://usage-ingest:4318).
	UsageIngestEndpoint string
	// QueueDir is the file_storage directory backing every exporter's sending queue.
	QueueDir string
}

// Route is one agent's export: spans carrying Agent in AgentAttribute are copied to Endpoint
// through a sampler at SamplingPercent (0 exports nothing, 100 everything).
type Route struct {
	Agent           string
	Endpoint        string
	SamplingPercent int32
}

// ValidateEndpoint reports whether endpoint is an http(s) URL the otlphttp exporter accepts.
func ValidateEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("endpoint %q: %w", endpoint, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("endpoint %q must be an http:// or https:// URL with a host", endpoint)
	}
	return nil
}

// Render returns the collector configuration as YAML. It is deterministic for a given input
// (routes are sorted; map keys are emitted sorted), so Hash of the result is a stable
// fingerprint the operator can compare and pin on the collector's pod template.
func Render(static Static, routes []Route) ([]byte, error) {
	if static.UsageIngestEndpoint == "" || static.QueueDir == "" {
		return nil, errors.New("otelconfig: UsageIngestEndpoint and QueueDir are required")
	}
	sorted := slices.Clone(routes)
	slices.SortFunc(sorted, func(a, b Route) int { return strings.Compare(a.Agent, b.Agent) })
	for _, r := range sorted {
		if r.Agent == "" {
			return nil, errors.New("otelconfig: route with empty agent")
		}
		if err := ValidateEndpoint(r.Endpoint); err != nil {
			return nil, fmt.Errorf("otelconfig: agent %s: %w", r.Agent, err)
		}
		if r.SamplingPercent < 0 || r.SamplingPercent > 100 {
			return nil, fmt.Errorf("otelconfig: agent %s: samplingPercent %d out of 0..100", r.Agent, r.SamplingPercent)
		}
	}

	exporters := map[string]any{
		"otlphttp/usage_ingest": exporter(static.UsageIngestEndpoint),
	}
	processors := map[string]any{"batch": map[string]any{}}
	pipelines := map[string]any{}
	cfg := map[string]any{
		"receivers": map[string]any{
			"otlp": map[string]any{"protocols": map[string]any{
				"grpc": map[string]any{"endpoint": "0.0.0.0:4317"},
				"http": map[string]any{"endpoint": "0.0.0.0:4318"},
			}},
		},
		"processors": processors,
		"extensions": map[string]any{
			"health_check": map[string]any{"endpoint": "0.0.0.0:13133"},
			"file_storage": map[string]any{"directory": static.QueueDir},
		},
		"exporters": exporters,
		"service": map[string]any{
			"extensions": []string{"health_check", "file_storage"},
			"pipelines":  pipelines,
		},
	}

	if len(sorted) == 0 {
		pipelines["traces"] = map[string]any{
			"receivers": []string{"otlp"}, "processors": []string{"batch"}, "exporters": []string{"otlphttp/usage_ingest"},
		}
		return yaml.Marshal(cfg)
	}

	// One export pipeline per distinct (endpoint, percent); the routing table names them.
	type target struct {
		endpoint string
		percent  int32
	}
	pipelineFor := map[target]string{}
	var table []map[string]any
	for _, r := range sorted {
		t := target{r.Endpoint, r.SamplingPercent}
		name, ok := pipelineFor[t]
		if !ok {
			id := targetID(r.Endpoint, r.SamplingPercent)
			name = "traces/" + id
			pipelineFor[t] = name
			exporters["otlphttp/"+id] = exporter(r.Endpoint)
			p := map[string]any{"receivers": []string{"routing/agentidp"}, "exporters": []string{"otlphttp/" + id}}
			if r.SamplingPercent < 100 {
				processors["probabilistic_sampler/"+id] = map[string]any{"sampling_percentage": r.SamplingPercent}
				p["processors"] = []string{"probabilistic_sampler/" + id}
			}
			pipelines[name] = p
		}
		// A matched span leaves the table (default action: move), so it must be sent to the
		// billing pipeline here too — unmatched spans reach it through default_pipelines.
		table = append(table, map[string]any{
			"condition": fmt.Sprintf(`span.attributes[%q] == %q`, AgentAttribute, r.Agent),
			"pipelines": []string{"traces/ingest", name},
		})
	}
	cfg["connectors"] = map[string]any{
		"routing/agentidp": map[string]any{
			"default_pipelines": []string{"traces/ingest"},
			"error_mode":        "ignore",
			"table":             table,
		},
	}
	pipelines["traces/in"] = map[string]any{
		"receivers": []string{"otlp"}, "processors": []string{"batch"}, "exporters": []string{"routing/agentidp"},
	}
	pipelines["traces/ingest"] = map[string]any{
		"receivers": []string{"routing/agentidp"}, "exporters": []string{"otlphttp/usage_ingest"},
	}
	return yaml.Marshal(cfg)
}

// Hash is a short, stable fingerprint of a rendered configuration.
func Hash(rendered []byte) string {
	sum := sha256.Sum256(rendered)
	return hex.EncodeToString(sum[:8])
}

func exporter(endpoint string) map[string]any {
	e := map[string]any{
		"endpoint":         endpoint,
		"retry_on_failure": map[string]any{"enabled": true},
		"sending_queue":    map[string]any{"enabled": true, "storage": "file_storage"},
	}
	if strings.HasPrefix(endpoint, "http://") {
		e["tls"] = map[string]any{"insecure": true}
	}
	return e
}

func targetID(endpoint string, percent int32) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%d", endpoint, percent))
	return "export_" + hex.EncodeToString(sum[:4])
}
