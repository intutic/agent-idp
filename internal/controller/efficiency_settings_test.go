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

package controller

import (
	"strings"
	"testing"
	"time"
)

func TestEfficiencySettingsFromEnv(t *testing.T) {
	defaults := EfficiencySettings{Enabled: true, Interval: 15 * time.Minute, IdleWindow: 24 * time.Hour, SizingWindow: 168 * time.Hour,
		PrometheusAddress: "http://prometheus-server.monitoring.svc.cluster.local"}
	applying := defaults
	applying.Apply = true
	noPrometheus := defaults
	noPrometheus.PrometheusAddress = ""
	for _, tc := range []struct {
		name string
		env  map[string]string
		want EfficiencySettings
		err  string // the variable the message names
	}{
		{"unset", nil, EfficiencySettings{}, ""},
		{"off, and nothing else is read", map[string]string{"EFFICIENCY_ENABLED": "false", "EFFICIENCY_INTERVAL": "soon", "COST_PROVIDER": "x"}, EfficiencySettings{}, ""},
		{"on", map[string]string{"EFFICIENCY_ENABLED": "true"}, defaults, ""},
		{"no Prometheus", map[string]string{"EFFICIENCY_ENABLED": "true", "PROMETHEUS_ADDRESS": "none"}, noPrometheus, ""},
		{"all set", map[string]string{"EFFICIENCY_ENABLED": "true", "EFFICIENCY_INTERVAL": "10s", "EFFICIENCY_IDLE_WINDOW": "1m", "EFFICIENCY_SIZING_WINDOW": "7m",
			"COST_PROVIDER": "opencost", "COST_ADDRESS": "http://opencost.opencost.svc:9003", "PROMETHEUS_ADDRESS": "http://prom.example"},
			EfficiencySettings{Enabled: true, Interval: 10 * time.Second, IdleWindow: time.Minute, SizingWindow: 7 * time.Minute,
				PrometheusAddress: "http://prom.example",
				CostProvider:      "opencost", CostAddress: "http://opencost.opencost.svc:9003"}, ""},
		{"applying", map[string]string{"EFFICIENCY_ENABLED": "true", "EFFICIENCY_APPLY": "true"}, applying, ""},
		{"applying, neither true nor false", map[string]string{"EFFICIENCY_ENABLED": "true", "EFFICIENCY_APPLY": "1"}, EfficiencySettings{}, "EFFICIENCY_APPLY"},
		{"neither true nor false", map[string]string{"EFFICIENCY_ENABLED": "yes"}, EfficiencySettings{}, "EFFICIENCY_ENABLED"},
		{"not a duration", map[string]string{"EFFICIENCY_ENABLED": "true", "EFFICIENCY_IDLE_WINDOW": "7d"}, EfficiencySettings{}, "EFFICIENCY_IDLE_WINDOW"},
		{"interval too short", map[string]string{"EFFICIENCY_ENABLED": "true", "EFFICIENCY_INTERVAL": "9s"}, EfficiencySettings{}, "EFFICIENCY_INTERVAL"},
		{"idle window too short", map[string]string{"EFFICIENCY_ENABLED": "true", "EFFICIENCY_IDLE_WINDOW": "59s"}, EfficiencySettings{}, "EFFICIENCY_IDLE_WINDOW"},
		{"sizing window too short", map[string]string{"EFFICIENCY_ENABLED": "true", "EFFICIENCY_SIZING_WINDOW": "-1h"}, EfficiencySettings{}, "EFFICIENCY_SIZING_WINDOW"},
		{"unknown provider", map[string]string{"EFFICIENCY_ENABLED": "true", "COST_PROVIDER": "cloudability", "COST_ADDRESS": "http://x"}, EfficiencySettings{}, "COST_PROVIDER"},
		{"a provider without an address", map[string]string{"EFFICIENCY_ENABLED": "true", "COST_PROVIDER": "kubecost"}, EfficiencySettings{}, "COST_ADDRESS"},
		{"an address without a provider", map[string]string{"EFFICIENCY_ENABLED": "true", "COST_ADDRESS": "http://x"}, EfficiencySettings{}, "COST_PROVIDER"},
	} {
		got, err := EfficiencySettingsFromEnv(func(k string) string { return tc.env[k] })
		if got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
		if (err != nil) != (tc.err != "") || (err != nil && !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: got error %v, want one naming %q", tc.name, err, tc.err)
		}
	}
}
