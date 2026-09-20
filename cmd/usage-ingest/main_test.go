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
	"os"
	"path/filepath"
	"testing"

	"github.com/ishangupta-ds/agent-idp/pkg/metering"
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
