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

package billing

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
)

// LagoBatchLimit is Lago's maximum events per POST /api/v1/events/batch.
const LagoBatchLimit = 100

// lagoEvent is Lago's usage event.
type lagoEvent struct {
	TransactionID          string            `json:"transaction_id"`
	ExternalSubscriptionID string            `json:"external_subscription_id"`
	Code                   string            `json:"code"`
	Timestamp              int64             `json:"timestamp"`
	Properties             map[string]string `json:"properties"`
}

type lago struct {
	base, token string
	client      *http.Client
}

func toLagoEvent(e Event) lagoEvent {
	props := map[string]string{"value": strconv.FormatFloat(e.Value, 'f', -1, 64), "agent": e.Agent}
	if e.Session != "" {
		props["session"] = e.Session
	}
	return lagoEvent{TransactionID: e.ID, ExternalSubscriptionID: e.Subject, Code: e.Meter, Timestamp: e.Time.Unix(), Properties: props}
}

// Send posts events in batches of LagoBatchLimit. A batch Lago refuses with 422 is retried one
// event at a time, so the malformed event alone is rejected and the rest are accepted.
func (l *lago) Send(ctx context.Context, events []Event) (Result, error) {
	var result Result
	for start := 0; start < len(events); start += LagoBatchLimit {
		end := min(start+LagoBatchLimit, len(events))
		chunk := events[start:end]
		batch := make([]lagoEvent, len(chunk))
		for i, e := range chunk {
			batch[i] = toLagoEvent(e)
		}
		status, reply, err := post(ctx, l.client, l.base+"/api/v1/events/batch", "application/json", l.token, map[string]any{"events": batch})
		if err != nil {
			return result, err
		}
		switch {
		case accepted(status):
			result.Accepted = append(result.Accepted, chunk...)
		case status == http.StatusUnprocessableEntity:
			for _, e := range chunk {
				status, reply, err := post(ctx, l.client, l.base+"/api/v1/events", "application/json", l.token, map[string]any{"event": toLagoEvent(e)})
				if err != nil {
					return result, err
				}
				switch {
				case accepted(status):
					result.Accepted = append(result.Accepted, e)
				case rejected(status):
					result.Rejected = append(result.Rejected, e)
				default:
					return result, fmt.Errorf("lago answered %d for event %s: %s", status, e.ID, reply)
				}
			}
		case rejected(status):
			result.Rejected = append(result.Rejected, chunk...)
		default:
			return result, fmt.Errorf("lago answered %d: %s", status, reply)
		}
	}
	return result, nil
}
