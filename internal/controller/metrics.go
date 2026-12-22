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
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// The operator's own metrics, served next to controller-runtime's on the manager's metrics
// endpoint (--metrics-bind-address; the chart's operator.metrics values choose TLS and scrape
// annotations). Names follow Prometheus conventions: a namespace prefix, a unit or _total
// suffix, bounded label values only.
var (
	// metricStalePoolsSwept counts auto-created per-agent sandbox pools the GC sweeper deleted
	// after their agent moved to a shared pool or turned sandboxing off.
	metricStalePoolsSwept = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agentidp_sandbox_stale_pools_swept_total",
		Help: "Auto-created per-agent SandboxWarmPool/SandboxTemplate pairs deleted by the GC sweeper because their ManagedAgent no longer uses them.",
	})
	// metricWedgedClaims is the number of this operator's SandboxClaims whose shutdownTime
	// passed more than wedgedClaimGrace ago and that still exist: agent-sandbox should have
	// torn them down, so a non-zero value points at its controller, not at this operator.
	metricWedgedClaims = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "agentidp_sandbox_wedged_claims",
		Help: "SandboxClaims owned by this operator still present well past their lifecycle shutdownTime (agent-sandbox did not tear them down).",
	})
	// metricSessionsEnded counts sessions the operator ended, by why.
	metricSessionsEnded = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "agentidp_sessions_ended_total",
		Help: "AgentSessions ended by the operator, by reason (ttl_expired, sandbox_gone, kagent_instance_gone).",
	}, []string{"reason"})
	// metricTelemetryRenders counts full renders of the telemetry ConfigMaps (every agent's
	// resolved settings plus the collector config).
	metricTelemetryRenders = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agentidp_telemetry_renders_total",
		Help: "Full renders of the telemetry-policies ConfigMap and the collector configuration.",
	})
	// metricEfficiencyFindings is the open findings of this cluster's EfficiencyReports, by type.
	metricEfficiencyFindings = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "agentidp_efficiency_findings",
		Help: "Open findings in this cluster's own EfficiencyReports, by finding type.",
	}, []string{"type"})
	metricEfficiencyCycle = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "agentidp_efficiency_cycle_seconds",
		Help:    "How long one evaluation of every EfficiencyReport target took.",
		Buckets: prometheus.ExponentialBuckets(0.1, 2, 11), // to 102 s: ten sources that each time out take 100 s
	})
)

// Session end reasons (metricSessionsEnded label values).
const (
	sessionEndReasonTTLExpired   = "ttl_expired"
	sessionEndReasonSandboxGone  = "sandbox_gone"
	sessionEndReasonInstanceGone = "kagent_instance_gone"
)

func init() {
	metrics.Registry.MustRegister(metricStalePoolsSwept, metricWedgedClaims, metricSessionsEnded, metricTelemetryRenders,
		metricEfficiencyFindings, metricEfficiencyCycle)
}
