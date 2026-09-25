// mock-billing is the kind/CI stand-in for a billing system: it speaks OpenMeter's ingest
// (CloudEvents, single or batch, POST /api/v1/events) and Lago's (POST /api/v1/events/batch
// and /api/v1/events), checks the bearer token, and keeps every event it accepted so a test
// can read them back (GET /received) and count duplicates. Nothing is deduplicated on
// purpose: a re-posted id shows up twice, which is exactly what an idempotency gate asserts
// against. DELETE /received clears the store.
package main

import (
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// received is one accepted event in the shape both wire formats reduce to.
type received struct {
	Format  string            `json:"format"` // openmeter | lago
	ID      string            `json:"id"`
	Subject string            `json:"subject"`
	Meter   string            `json:"meter"`
	Value   float64           `json:"value"`
	Time    string            `json:"time"`
	Props   map[string]string `json:"properties,omitempty"`
	At      time.Time         `json:"receivedAt"`
	Request int               `json:"request"` // ordinal of the HTTP request that carried it
}

type store struct {
	mu       sync.Mutex
	events   []received
	requests int
}

func (s *store) add(evs []received) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	for i := range evs {
		evs[i].At = time.Now().UTC()
		evs[i].Request = s.requests
	}
	s.events = append(s.events, evs...)
}

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	flag.Parse()
	token := os.Getenv("MOCK_BILLING_TOKEN")
	st := &store{}

	authed := func(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	// OpenMeter: a CloudEvent or a CloudEvents batch.
	mux.HandleFunc("POST /api/v1/events", authed(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
		ct := r.Header.Get("Content-Type")
		if strings.HasPrefix(ct, "application/json") && strings.Contains(string(body), `"event"`) {
			// Lago's single-event shape shares the path.
			var req struct {
				Event lagoEvent `json:"event"`
			}
			if err := json.Unmarshal(body, &req); err != nil || req.Event.TransactionID == "" {
				http.Error(w, `{"error":"bad event"}`, http.StatusUnprocessableEntity)
				return
			}
			if req.Event.Code == "reject-me" {
				http.Error(w, `{"error":"unknown billable metric"}`, http.StatusUnprocessableEntity)
				return
			}
			st.add([]received{fromLago(req.Event)})
			w.WriteHeader(http.StatusOK)
			return
		}
		var batch []cloudEvent
		if strings.HasPrefix(ct, "application/cloudevents-batch+json") {
			if err := json.Unmarshal(body, &batch); err != nil {
				http.Error(w, `{"error":"bad batch"}`, http.StatusBadRequest)
				return
			}
		} else {
			var one cloudEvent
			if err := json.Unmarshal(body, &one); err != nil {
				http.Error(w, `{"error":"bad event"}`, http.StatusBadRequest)
				return
			}
			batch = []cloudEvent{one}
		}
		out := make([]received, 0, len(batch))
		for _, e := range batch {
			if e.ID == "" || e.Type == "" || e.Subject == "" {
				http.Error(w, `{"error":"id, type and subject are required"}`, http.StatusBadRequest)
				return
			}
			out = append(out, fromCloudEvent(e))
		}
		st.add(out)
		w.WriteHeader(http.StatusNoContent)
	}))

	// Lago: batch of at most 100; a batch carrying a "reject-me" code is refused with 422.
	mux.HandleFunc("POST /api/v1/events/batch", authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Events []lagoEvent `json:"events"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&req); err != nil {
			http.Error(w, `{"error":"bad batch"}`, http.StatusBadRequest)
			return
		}
		if len(req.Events) > 100 {
			http.Error(w, `{"error":"too many events"}`, http.StatusUnprocessableEntity)
			return
		}
		out := make([]received, 0, len(req.Events))
		for _, e := range req.Events {
			if e.Code == "reject-me" || e.TransactionID == "" {
				http.Error(w, `{"error":"unknown billable metric"}`, http.StatusUnprocessableEntity)
				return
			}
			out = append(out, fromLago(e))
		}
		st.add(out)
		w.WriteHeader(http.StatusOK)
	}))

	// GET /received?subject=&meter=&id= lists accepted events; DELETE clears them.
	mux.HandleFunc("/received", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodDelete:
			st.mu.Lock()
			st.events, st.requests = nil, 0
			st.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case http.MethodGet:
			q := r.URL.Query()
			st.mu.Lock()
			var out []received
			for _, e := range st.events {
				if (q.Get("subject") == "" || e.Subject == q.Get("subject")) &&
					(q.Get("meter") == "" || e.Meter == q.Get("meter")) &&
					(q.Get("id") == "" || e.ID == q.Get("id")) &&
					(q.Get("agent") == "" || e.Props["agent"] == q.Get("agent")) {
					out = append(out, e)
				}
			}
			st.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if out == nil {
				out = []received{}
			}
			_ = json.NewEncoder(w).Encode(out)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	log.Printf("mock-billing listening on %s (token check %v)", *addr, token != "")
	log.Fatal(http.ListenAndServe(*addr, mux))
}

type cloudEvent struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Subject string `json:"subject"`
	Time    string `json:"time"`
	Data    struct {
		Value   float64 `json:"value"`
		Agent   string  `json:"agent"`
		Session string  `json:"session"`
	} `json:"data"`
}

func fromCloudEvent(e cloudEvent) received {
	return received{Format: "openmeter", ID: e.ID, Subject: e.Subject, Meter: e.Type, Value: e.Data.Value, Time: e.Time,
		Props: map[string]string{"agent": e.Data.Agent, "session": e.Data.Session}}
}

type lagoEvent struct {
	TransactionID          string            `json:"transaction_id"`
	ExternalSubscriptionID string            `json:"external_subscription_id"`
	Code                   string            `json:"code"`
	Timestamp              int64             `json:"timestamp"`
	Properties             map[string]string `json:"properties"`
}

func fromLago(e lagoEvent) received {
	value, _ := strconv.ParseFloat(e.Properties["value"], 64)
	return received{Format: "lago", ID: e.TransactionID, Subject: e.ExternalSubscriptionID, Meter: e.Code, Value: value,
		Time: time.Unix(e.Timestamp, 0).UTC().Format(time.RFC3339), Props: e.Properties}
}
