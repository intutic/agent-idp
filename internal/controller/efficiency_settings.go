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
	"cmp"
	"fmt"
	"time"

	"github.com/intutic/agent-idp/pkg/costsource"
)

// EfficiencySettings is how EfficiencyReports are written, for the whole operator.
type EfficiencySettings struct {
	Enabled bool
	// Interval is how often every target is judged; IdleWindow how long something must be idle, and
	// SizingWindow how long its use must be seen, before there is a finding.
	Interval, IdleWindow, SizingWindow time.Duration
	// Apply lets owners have the findings that stop idle capacity applied (AnnotationEfficiency).
	Apply bool
	// PrometheusAddress is empty when there is no Prometheus: what needs its measurements is not judged.
	PrometheusAddress string
	// CostProvider is opencost, kubecost or empty: no money in the reports.
	CostProvider, CostAddress string
}

// EfficiencySettingsFromEnv reads the chart's EFFICIENCY_*, COST_* and PROMETHEUS_ADDRESS variables.
// While the feature is off, nothing but the switch is read.
func EfficiencySettingsFromEnv(getenv func(string) string) (EfficiencySettings, error) {
	switch v := getenv("EFFICIENCY_ENABLED"); v {
	case "", "false":
		return EfficiencySettings{}, nil
	case "true":
	default:
		return EfficiencySettings{}, fmt.Errorf("EFFICIENCY_ENABLED %q is neither true nor false", v)
	}
	s := EfficiencySettings{Enabled: true, CostProvider: getenv("COST_PROVIDER"), CostAddress: getenv("COST_ADDRESS")}
	switch v := getenv("EFFICIENCY_APPLY"); v {
	case "", "false":
	case "true":
		s.Apply = true
	default:
		return EfficiencySettings{}, fmt.Errorf("EFFICIENCY_APPLY %q is neither true nor false", v)
	}
	if a := cmp.Or(getenv("PROMETHEUS_ADDRESS"), defaultPrometheusAddress); a != "none" {
		s.PrometheusAddress = a
	}
	for _, d := range []struct {
		name, fallback string
		least          time.Duration
		into           *time.Duration
	}{
		{"EFFICIENCY_INTERVAL", "15m", 10 * time.Second, &s.Interval},
		{"EFFICIENCY_IDLE_WINDOW", "24h", time.Minute, &s.IdleWindow},
		{"EFFICIENCY_SIZING_WINDOW", "168h", time.Minute, &s.SizingWindow},
	} {
		v, err := time.ParseDuration(cmp.Or(getenv(d.name), d.fallback))
		if err != nil {
			return EfficiencySettings{}, fmt.Errorf("%s: %w", d.name, err)
		}
		if v < d.least {
			return EfficiencySettings{}, fmt.Errorf("%s %s is under %s", d.name, v, d.least)
		}
		*d.into = v
	}
	if s.CostProvider != "" || s.CostAddress != "" {
		if _, err := costsource.New(s.CostProvider, s.CostAddress); err != nil {
			return EfficiencySettings{}, fmt.Errorf("COST_PROVIDER and COST_ADDRESS: %w", err)
		}
	}
	return s, nil
}
