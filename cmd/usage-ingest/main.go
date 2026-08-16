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

// Command usage-ingest is the M9 metering pipeline's OTLP/HTTP trace receiver: the OTel
// Collector (see charts/agent-idp/templates/metering/otel-collector.yaml) forwards
// LiteLLM's spans here via its otlphttp exporter; this binary decodes them, maps each span
// to zero or more
// pkg/metering.UsageEvent values (pkg/metering.MapSpan), and inserts them into Postgres.
//
// Endpoint: POST /v1/traces, matching the OTLP/HTTP spec's default path — the Collector's
// otlphttp exporter appends this path to its configured base endpoint automatically, so
// the endpoint config below only needs the base.
//
// Wire format: application/x-protobuf only (the Collector's default and the only encoding
// this binary supports) — application/json OTLP requests are rejected with 415, since
// supporting both would require an extra JSON-to-proto shim this milestone doesn't need.
package main

import (
	"compress/gzip"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"

	coltracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"

	"github.com/ishangupta-ds/agent-idp/pkg/metering"
)

const maxRequestBodyBytes = 16 << 20 // 16MiB — generous for a batch of spans; caps a misbehaving/malicious sender

func main() {
	addr := flag.String("addr", ":4318", "address to listen on (4318 matches the OTLP/HTTP convention)")
	flag.Parse()

	dsn := requireEnv("USAGE_INGEST_POSTGRES_DSN")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	store, err := metering.Open(ctx, dsn)
	if err != nil {
		log.Fatalf("connecting to postgres: %v", err)
	}
	defer store.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/traces", handleTraces(store))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })

	srv := &http.Server{Addr: *addr, Handler: mux}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
	}()

	log.Printf("usage-ingest listening on %s", *addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("serve: %v", err)
	}
}

// handleTraces decodes one ExportTraceServiceRequest and inserts every UsageEvent MapSpan
// derives from it. Per-event insert errors are logged and skipped rather than aborting the
// whole batch — one bad row (e.g. a transient connection blip) shouldn't cause the
// Collector to retry an entire batch whose other spans already landed successfully.
func handleTraces(store *metering.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/x-protobuf" {
			http.Error(w, fmt.Sprintf("unsupported content-type %q: only application/x-protobuf is accepted", ct), http.StatusUnsupportedMediaType)
			return
		}

		bodyReader := r.Body
		// The OTel Collector's otlphttp exporter gzip-compresses by default (verified
		// live: it sent Content-Encoding: gzip against this exact endpoint, and decoding
		// the raw body as protobuf without this failed every export with a 400) — any real
		// OTLP/HTTP sender may do the same, so this isn't a Collector-specific quirk to
		// special-case away in its config, it's the standard behavior to accept.
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, "invalid gzip body", http.StatusBadRequest)
				return
			}
			defer gz.Close()
			bodyReader = gz
		}

		body, err := io.ReadAll(io.LimitReader(bodyReader, maxRequestBodyBytes+1))
		if err != nil {
			http.Error(w, "reading body", http.StatusBadRequest)
			return
		}
		if len(body) > maxRequestBodyBytes {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}

		var req coltracev1.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			http.Error(w, "invalid OTLP protobuf payload", http.StatusBadRequest)
			return
		}

		inserted, failed := ingest(r.Context(), store, &req)
		if failed > 0 {
			log.Printf("usage-ingest: inserted %d events, %d failed", inserted, failed)
		}

		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
		resp, _ := proto.Marshal(&coltracev1.ExportTraceServiceResponse{})
		w.Write(resp)
	}
}

func ingest(ctx context.Context, store *metering.Store, req *coltracev1.ExportTraceServiceRequest) (inserted, failed int) {
	for _, rs := range req.GetResourceSpans() {
		resourceAttrs := rs.GetResource().GetAttributes()
		for _, ss := range rs.GetScopeSpans() {
			for _, span := range ss.GetSpans() {
				for _, event := range metering.MapSpan(resourceAttrs, span) {
					if err := store.Insert(ctx, event); err != nil {
						log.Printf("usage-ingest: insert failed for span %s/%s meter %s: %v", event.TraceID, event.SpanID, event.Meter, err)
						failed++
						continue
					}
					inserted++
				}
			}
		}
	}
	return inserted, failed
}

func requireEnv(name string) string {
	v := os.Getenv(name)
	if v == "" {
		log.Fatalf("required env var %s is not set", name)
	}
	return v
}
