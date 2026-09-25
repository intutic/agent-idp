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
	"time"
)

// openMeterBatchContentType is the CloudEvents batch media type OpenMeter's ingest accepts
// alongside single events.
const openMeterBatchContentType = "application/cloudevents-batch+json"

// openMeterSource is the CloudEvents source every event carries.
const openMeterSource = "agent-idp"

// cloudEvent is the CloudEvents 1.0 JSON envelope OpenMeter ingests.
type cloudEvent struct {
	SpecVersion     string          `json:"specversion"`
	ID              string          `json:"id"`
	Source          string          `json:"source"`
	Type            string          `json:"type"`
	Subject         string          `json:"subject"`
	Time            string          `json:"time"`
	DataContentType string          `json:"datacontenttype"`
	Data            cloudEventUsage `json:"data"`
}

type cloudEventUsage struct {
	Value   float64 `json:"value"`
	Agent   string  `json:"agent"`
	Session string  `json:"session,omitempty"`
}

type openMeter struct {
	base, token string
	client      *http.Client
}

func toCloudEvent(e Event) cloudEvent {
	return cloudEvent{
		SpecVersion: "1.0", ID: e.ID, Source: openMeterSource, Type: e.Meter, Subject: e.Subject,
		Time: e.Time.UTC().Format(time.RFC3339Nano), DataContentType: "application/json",
		Data: cloudEventUsage{Value: e.Value, Agent: e.Agent, Session: e.Session},
	}
}

// Send posts events as one CloudEvents batch. OpenMeter accepts or refuses the batch as a
// whole; a refusal that is not auth or rate limiting rejects every event in it.
func (o *openMeter) Send(ctx context.Context, events []Event) (Result, error) {
	if len(events) == 0 {
		return Result{}, nil
	}
	batch := make([]cloudEvent, len(events))
	for i, e := range events {
		batch[i] = toCloudEvent(e)
	}
	status, reply, err := post(ctx, o.client, o.base+"/api/v1/events", openMeterBatchContentType, o.token, batch)
	if err != nil {
		return Result{}, err
	}
	switch {
	case accepted(status):
		return Result{Accepted: events}, nil
	case rejected(status):
		return Result{Rejected: events}, fmt.Errorf("openmeter refused the batch: %d %s", status, reply)
	default:
		return Result{}, fmt.Errorf("openmeter answered %d: %s", status, reply)
	}
}
