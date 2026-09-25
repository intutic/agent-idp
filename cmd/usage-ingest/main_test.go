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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/metering/decisionlog"
)

func TestTelemetryConfig_ReloadAndGet(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "ma-default-my-agent", `{"samplingPercent":25,"retentionDays":14,"exportTarget":"UsageIngest"}`)

	cfg := newTelemetryConfig()
	cfg.reload(dir)

	got := cfg.get("ma-default-my-agent")
	want := metering.TelemetrySettings{SamplingPercent: 25, RetentionDays: 14, ExportTarget: "UsageIngest"}
	if got != want {
		t.Errorf("get() = %+v, want %+v", got, want)
	}
}

func TestTelemetryConfig_GetFallsBackToBuiltInForUnknownAgent(t *testing.T) {
	cfg := newTelemetryConfig()
	got := cfg.get("ma-default-never-seen")
	if got != metering.BuiltInTelemetrySettings {
		t.Errorf("get() for an unknown agent = %+v, want BuiltInTelemetrySettings %+v (never a zero value)", got, metering.BuiltInTelemetrySettings)
	}
}

func TestTelemetryConfig_ReloadSkipsConfigMapBookkeepingEntries(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "ma-default-my-agent", `{"samplingPercent":100,"retentionDays":30,"exportTarget":"UsageIngest"}`)
	writeFile(t, dir, "..data", `not real settings, kubernetes bookkeeping`)
	if err := os.Mkdir(filepath.Join(dir, "..2026_08_19"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	cfg := newTelemetryConfig()
	cfg.reload(dir)

	if len(cfg.agents()) != 1 {
		t.Fatalf("agents() = %v, want exactly [ma-default-my-agent] — ConfigMap bookkeeping entries must be skipped", cfg.agents())
	}
}

func TestTelemetryConfig_ReloadSkipsMalformedEntryWithoutAbortingOthers(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "ma-default-good-agent", `{"samplingPercent":100,"retentionDays":30,"exportTarget":"UsageIngest"}`)
	writeFile(t, dir, "ma-default-bad-agent", `not json`)

	cfg := newTelemetryConfig()
	cfg.reload(dir)

	if got := cfg.get("ma-default-good-agent"); got.SamplingPercent != 100 {
		t.Errorf("good-agent settings = %+v, want the real parsed value despite the sibling malformed entry", got)
	}
	if _, ok := cfgHas(cfg, "ma-default-bad-agent"); ok {
		t.Error("bad-agent should have no entry (malformed JSON), want fallback via get(), not a stored bad value")
	}
}

func TestTelemetryConfig_ReloadReplacesStaleEntries(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "ma-default-agent-a", `{"samplingPercent":100,"retentionDays":30,"exportTarget":"UsageIngest"}`)

	cfg := newTelemetryConfig()
	cfg.reload(dir)
	if len(cfg.agents()) != 1 {
		t.Fatalf("agents() after first reload = %v, want 1 entry", cfg.agents())
	}

	if err := os.Remove(filepath.Join(dir, "ma-default-agent-a")); err != nil {
		t.Fatalf("removing entry: %v", err)
	}
	writeFile(t, dir, "ma-default-agent-b", `{"samplingPercent":50,"retentionDays":7,"exportTarget":"UsageIngest"}`)
	cfg.reload(dir)

	if got := cfg.agents(); len(got) != 1 || got[0] != "ma-default-agent-b" {
		t.Errorf("agents() after second reload = %v, want exactly [ma-default-agent-b] — a full replace, not a merge", got)
	}
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("writing %s: %v", name, err)
	}
}

func cfgHas(cfg *telemetryConfig, agent string) (metering.TelemetrySettings, bool) {
	cfg.mu.RLock()
	defer cfg.mu.RUnlock()
	s, ok := cfg.settings[agent]
	return s, ok
}

type fakeDecisionStore struct{ events []decisionlog.Event }

func (f *fakeDecisionStore) InsertDecision(_ context.Context, e decisionlog.Event) error {
	f.events = append(f.events, e)
	return nil
}

// POST /v1/decisions keeps the records of agents whose resolved TelemetryPolicy asks for
// decision logs and drops the rest — the one place decisionLogs is enforced.
func TestHandleDecisions_GatesOnTheAgentsTelemetrySettings(t *testing.T) {
	cfg := newTelemetryConfig()
	cfg.settings["ma-team-loud"] = metering.TelemetrySettings{DecisionLogs: true, RetentionDays: 30}
	cfg.settings["ma-team-quiet"] = metering.TelemetrySettings{DecisionLogs: false, RetentionDays: 30}
	store := &fakeDecisionStore{}
	h := handleDecisions(store, cfg)

	body := `[{"agent":"ma-team-loud","source":"gateway","direction":"request","rule":"dlp.openai-api-key","verdict":"ENHANCE"},
	          {"agent":"ma-team-quiet","source":"guardian","direction":"request","rule":"dlp.openai-api-key","verdict":"ENHANCE"},
	          {"agent":"ma-team-unknown","source":"guardian","direction":"response","verdict":"KILL"}]`
	req := httptest.NewRequest(http.MethodPost, "/v1/decisions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	var counts map[string]int
	if err := json.Unmarshal(rec.Body.Bytes(), &counts); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if counts["stored"] != 1 || counts["dropped"] != 2 {
		t.Fatalf("counts = %v, want 1 stored (loud) and 2 dropped (quiet, unknown → built-in settings)", counts)
	}
	if len(store.events) != 1 || store.events[0].Agent != "ma-team-loud" || store.events[0].Timestamp.IsZero() {
		t.Fatalf("stored = %+v", store.events)
	}

	// A single object body is accepted too; a record without its identity is refused.
	rec = httptest.NewRecorder()
	single := `{"agent":"ma-team-loud","source":"guardian","direction":"request","verdict":"KILL","rule":"killswitch"}`
	h(rec, httptest.NewRequest(http.MethodPost, "/v1/decisions", strings.NewReader(single)))
	if rec.Code != http.StatusAccepted || len(store.events) != 2 {
		t.Fatalf("single record: status %d, stored %d", rec.Code, len(store.events))
	}
	rec = httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/v1/decisions", strings.NewReader(`{"source":"guardian","verdict":"KILL"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a record without an agent must be refused, got %d", rec.Code)
	}
}

func TestHandleTelemetrySettings_ReportsTheLiveSettings(t *testing.T) {
	cfg := newTelemetryConfig()
	cfg.settings["ma-team-loud"] = metering.TelemetrySettings{DecisionLogs: true, RetentionDays: 9}
	h := handleTelemetrySettings(cfg)

	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/v1/telemetry-settings?agent=ma-team-loud", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"decisionLogs":true`) || !strings.Contains(rec.Body.String(), `"retentionDays":9`) {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/v1/telemetry-settings?agent=ma-team-unknown", nil))
	if !strings.Contains(rec.Body.String(), `"decisionLogs":false`) {
		t.Fatalf("an unknown agent must report the built-in settings, got %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/v1/telemetry-settings", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a query without an agent must be refused, got %d", rec.Code)
	}
}
