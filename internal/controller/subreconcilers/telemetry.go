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

package subreconcilers

import (
	"context"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// TelemetryStub is the M2 placeholder for the telemetry sub-reconciler (LLD §2's
// `r.telemetry.Ensure(ctx, ma)`). Unlike the other five, its condition
// (ConditionTelemetryReady) is deliberately excluded from the ManagedAgent Ready
// aggregation — a metering hiccup should not block an otherwise-healthy agent from
// serving. M9 replaces this with the real OTel Collector / usage-ingest wiring.
type TelemetryStub struct{}

func (TelemetryStub) Name() string { return "telemetry" }

func (TelemetryStub) ConditionType() string { return platformv1alpha1.ConditionTelemetryReady }

func (TelemetryStub) Reconcile(_ context.Context, _ *platformv1alpha1.ManagedAgent) (Outcome, error) {
	return NotImplemented("TelemetryNotImplemented"), nil
}

func (TelemetryStub) Teardown(_ context.Context, _ *platformv1alpha1.ManagedAgent) error {
	return nil
}
