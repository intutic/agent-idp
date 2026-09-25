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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func events(n int) []Event {
	out := make([]Event, n)
	for i := range out {
		out[i] = Event{ID: "key-" + strings.Repeat("x", i%3) + string(rune('a'+i%26)),
			Time: time.Unix(1_700_000_000+int64(i), 0), Subject: "acct-1", Meter: "tokens_in",
			Value: float64(i + 1), Agent: "ma-ns-a", Session: "s1"}
	}
	return out
}

func TestOpenMeterSendsOneCloudEventsBatchWithTheBearer(t *testing.T) {
	var got []cloudEvent
	var auth, contentType, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, contentType, path = r.Header.Get("Authorization"), r.Header.Get("Content-Type"), r.URL.Path
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("batch is not a CloudEvents array: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	sink, err := New(Options{Exporter: ExporterOpenMeter, Endpoint: srv.URL + "/", Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	in := events(3)
	res, err := sink.Send(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Accepted) != 3 || len(res.Rejected) != 0 {
		t.Fatalf("result = %+v, want all accepted", res)
	}
	if auth != "Bearer tok" || contentType != openMeterBatchContentType || path != "/api/v1/events" {
		t.Errorf("request auth=%q type=%q path=%q", auth, contentType, path)
	}
	if len(got) != 3 || got[0].ID != in[0].ID || got[0].Type != "tokens_in" || got[0].Subject != "acct-1" ||
		got[0].Data.Value != 1 || got[0].SpecVersion != "1.0" {
		t.Errorf("cloud events = %+v", got)
	}
}

func TestOpenMeterRejectsTheBatchOnA400AndRetriesOnA5xx(t *testing.T) {
	status := http.StatusBadRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()
	sink, _ := New(Options{Exporter: ExporterOpenMeter, Endpoint: srv.URL, Token: "tok"})

	res, err := sink.Send(context.Background(), events(2))
	if err == nil || len(res.Rejected) != 2 || len(res.Accepted) != 0 {
		t.Fatalf("400: res=%+v err=%v, want every event rejected with an error", res, err)
	}
	status = http.StatusBadGateway
	res, err = sink.Send(context.Background(), events(2))
	if err == nil || len(res.Rejected) != 0 || len(res.Accepted) != 0 {
		t.Fatalf("502: res=%+v err=%v, want nothing decided so the batch is retried", res, err)
	}
	status = http.StatusUnauthorized
	res, err = sink.Send(context.Background(), events(1))
	if err == nil || len(res.Rejected) != 0 {
		t.Fatalf("401: res=%+v err=%v, want a retryable error, not a rejection", res, err)
	}
}

func TestLagoBatchesByHundredAndFallsBackToSinglePostsOn422(t *testing.T) {
	var batchSizes []int
	var singles []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer lago-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/api/v1/events/batch":
			var req struct {
				Events []lagoEvent `json:"events"`
			}
			_ = json.Unmarshal(body, &req)
			batchSizes = append(batchSizes, len(req.Events))
			for _, e := range req.Events {
				if e.TransactionID == "poison" {
					w.WriteHeader(http.StatusUnprocessableEntity)
					return
				}
			}
			w.WriteHeader(http.StatusOK)
		case "/api/v1/events":
			var req struct {
				Event lagoEvent `json:"event"`
			}
			_ = json.Unmarshal(body, &req)
			singles = append(singles, req.Event.TransactionID)
			if req.Event.TransactionID == "poison" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			if req.Event.Properties["value"] == "" || req.Event.ExternalSubscriptionID == "" || req.Event.Code == "" || req.Event.Timestamp == 0 {
				t.Errorf("lago event incomplete: %+v", req.Event)
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sink, err := New(Options{Exporter: ExporterLago, Endpoint: srv.URL, Token: "lago-key"})
	if err != nil {
		t.Fatal(err)
	}
	in := events(150)
	in[120].ID = "poison"
	res, err := sink.Send(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if len(batchSizes) != 2 || batchSizes[0] != 100 || batchSizes[1] != 50 {
		t.Errorf("batch sizes = %v, want [100 50]", batchSizes)
	}
	if len(singles) != 50 {
		t.Errorf("single posts = %d, want the refused batch replayed one by one", len(singles))
	}
	if len(res.Accepted) != 149 || len(res.Rejected) != 1 || res.Rejected[0].ID != "poison" {
		t.Errorf("accepted=%d rejected=%v", len(res.Accepted), res.Rejected)
	}
}

func TestNewRefusesAnUnknownExporter(t *testing.T) {
	if _, err := New(Options{Exporter: "stripe"}); err == nil {
		t.Fatal("want an error for an unknown exporter")
	}
}
