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

package metering

import "fmt"

// BuildSpanIdempotencyKey builds the dedup key for a span-derived UsageEvent: one span can
// report multiple meters (tokens_in, tokens_out, usd_cost all come off the same LiteLLM
// request span), so the meter itself is part of the key — otherwise inserting the second
// meter for the same span would collide with the first's key and be silently dropped by
// ON CONFLICT DO NOTHING.
func BuildSpanIdempotencyKey(traceID, spanID string, meter Meter) string {
	return fmt.Sprintf("trace:%s:span:%s:meter:%s", traceID, spanID, meter)
}

// BuildSessionMinuteIdempotencyKey builds the dedup key for a heartbeat-style UsageEvent
// that isn't derived from any single span — the operator's own sandbox_seconds emission,
// keyed to a specific session and minute bucket so a reconciler retry (or a crash-and-
// resume) within the same minute never double-counts, while still allowing exactly one
// event per session per meter per minute to land.
func BuildSessionMinuteIdempotencyKey(sessionUID string, meter Meter, minuteBucket string) string {
	return fmt.Sprintf("session:%s:%s:%s", sessionUID, meter, minuteBucket)
}
