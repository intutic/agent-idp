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

package otelconfig

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

var static = Static{UsageIngestEndpoint: "http://usage-ingest:4318", QueueDir: "/var/lib/otelcol/queue"}

func parse(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := yaml.Unmarshal(b, &m); err != nil {
		t.Fatalf("rendered config is not YAML: %v\n%s", err, b)
	}
	return m
}

func TestRender_NoRoutesIsTheStaticPipeline(t *testing.T) {
	b, err := Render(static, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := parse(t, b)
	if _, has := m["connectors"]; has {
		t.Errorf("no routes must render no routing connector:\n%s", b)
	}
	pipelines := m["service"].(map[string]any)["pipelines"].(map[string]any)
	if len(pipelines) != 1 || pipelines["traces"] == nil {
		t.Errorf("pipelines = %v, want just traces", pipelines)
	}
	if !strings.Contains(string(b), "endpoint: http://usage-ingest:4318") {
		t.Errorf("usage-ingest exporter missing:\n%s", b)
	}
}

func TestRender_RoutesShareOnePipelinePerTargetAndKeepBilling(t *testing.T) {
	routes := []Route{
		{Agent: "ma-team-a-planner", Endpoint: "http://sink.team-a.svc:4318", SamplingPercent: 25},
		{Agent: "ma-team-a-coder", Endpoint: "http://sink.team-a.svc:4318", SamplingPercent: 25},
		{Agent: "ma-team-b-bot", Endpoint: "https://otlp.example.com", SamplingPercent: 100},
		{Agent: "ma-team-c-quiet", Endpoint: "http://sink.team-c.svc:4318", SamplingPercent: 0},
	}
	b, err := Render(static, routes)
	if err != nil {
		t.Fatal(err)
	}
	m := parse(t, b)
	pipelines := m["service"].(map[string]any)["pipelines"].(map[string]any)
	// in + ingest + three distinct (endpoint, percent) targets.
	if len(pipelines) != 5 {
		t.Errorf("pipelines = %d, want 5: %v", len(pipelines), pipelines)
	}
	table := m["connectors"].(map[string]any)["routing/agentidp"].(map[string]any)["table"].([]any)
	if len(table) != 4 {
		t.Fatalf("table rows = %d, want one per agent", len(table))
	}
	first := table[0].(map[string]any)
	if first["condition"] != `span.attributes["metadata.user_api_key_alias"] == "ma-team-a-coder"` {
		t.Errorf("rows must be sorted by agent and match the LiteLLM key alias; first = %v", first)
	}
	for _, row := range table {
		ps := row.(map[string]any)["pipelines"].([]any)
		if len(ps) != 2 || ps[0] != "traces/ingest" {
			t.Errorf("every matched span must still reach billing: %v", ps)
		}
	}
	processors := m["processors"].(map[string]any)
	samplers := 0
	for name, p := range processors {
		if strings.HasPrefix(name, "probabilistic_sampler/") {
			samplers++
			pct := p.(map[string]any)["sampling_percentage"].(float64)
			if pct != 25 && pct != 0 {
				t.Errorf("unexpected sampler %s = %v", name, pct)
			}
		}
	}
	if samplers != 2 {
		t.Errorf("samplers = %d, want 2 (25%% and 0%%; 100%% needs none)", samplers)
	}
	exporters := m["exporters"].(map[string]any)
	for name, e := range exporters {
		ep := e.(map[string]any)["endpoint"].(string)
		_, insecure := e.(map[string]any)["tls"]
		if strings.HasPrefix(ep, "https://") && insecure {
			t.Errorf("%s: https exporter must not be tls.insecure", name)
		}
		if strings.HasPrefix(ep, "http://") && !insecure {
			t.Errorf("%s: plain-http exporter needs tls.insecure", name)
		}
	}
	if b2, _ := Render(static, []Route{routes[2], routes[0], routes[3], routes[1]}); Hash(b2) != Hash(b) {
		t.Error("render must be deterministic regardless of route order")
	}
}

func TestRender_RejectsBadInput(t *testing.T) {
	for _, r := range []Route{
		{Agent: "a", Endpoint: "sink:4318", SamplingPercent: 10},
		{Agent: "a", Endpoint: "grpc://sink:4317", SamplingPercent: 10},
		{Agent: "", Endpoint: "http://sink:4318", SamplingPercent: 10},
		{Agent: "a", Endpoint: "http://sink:4318", SamplingPercent: 101},
	} {
		if _, err := Render(static, []Route{r}); err == nil {
			t.Errorf("route %+v must be rejected", r)
		}
	}
	if _, err := Render(Static{}, nil); err == nil {
		t.Error("empty static config must be rejected")
	}
}
