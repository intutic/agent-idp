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
//
// M16/D17 retention: this binary also mounts the telemetry-policies ConfigMap (rendered by
// internal/controller.TelemetryRenderReconciler — a directory of one file per agent, K8s's
// standard ConfigMap volume projection) and periodically sweeps usage_events, deleting each
// agent's rows past its own resolved RetentionDays. Deliberately K8s-API-free: this binary
// reads its config from a mounted file tree, never talks to the API server directly, matching
// its own long-standing "no direct K8s API dependency" design.
//
// SamplingPercent is deliberately NOT applied here — usage_events is billing-authoritative
// (see telemetryConfig's doc). Since 2026-09-24 it is enforced upstream instead, by the
// OpenTelemetry Collector on the EXPORT copy of an agent's spans (pkg/metering/otelconfig):
// the copy this binary receives is always complete.
//
// Slice G: POST /v1/decisions takes guardrail decision records (pkg/metering/decisionlog) from
// the gateway ext-proc and the guardians and stores those whose agent's resolved
// TelemetrySettings.DecisionLogs is true — the one place the setting is enforced, so the
// emitters send unconditionally and never need to know policy. The retention sweep applies
// each agent's RetentionDays to decision_logs as it does to usage_events.
package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"

	coltracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"

	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/metering/decisionlog"
)

const maxRequestBodyBytes = 16 << 20 // 16MiB — generous for a batch of spans; caps a misbehaving/malicious sender

// telemetryConfigReloadInterval is the poll on the mounted file tree. The operator renders
// the source ConfigMap on agent and policy changes, but the kubelet projects it into this
// volume on its own sync period (about a minute), so reloading faster buys nothing.
const telemetryConfigReloadInterval = 30 * time.Second

// retentionSweepInterval is deliberately coarse: retention is a day-granularity control
// (RetentionDays), not a real-time one — sweeping once an hour is more than enough
// responsiveness without hammering Postgres with per-agent DELETEs continuously.
const retentionSweepInterval = time.Hour

func main() {
	addr := flag.String("addr", ":4318", "address to listen on (4318 matches the OTLP/HTTP convention)")
	telemetryConfigDir := flag.String("telemetry-config-dir", os.Getenv("TELEMETRY_CONFIG_DIR"),
		"directory the telemetry-policies ConfigMap is mounted at (one file per agent, JSON-encoded "+
			"metering.TelemetrySettings) — retention sweeping is disabled when empty")

	billingCredentialsDir := flag.String("billing-credentials-dir", os.Getenv("BILLING_CREDENTIALS_DIR"),
		"directory the billing-credentials Secret is mounted at (one file per TelemetryPolicy credential key); "+
			"the billing export loop needs it and the telemetry config dir")
	billingExportInterval := flag.Duration("billing-export-interval", envDuration("BILLING_EXPORT_INTERVAL", 30*time.Second),
		"how often the usage_events outbox is posted to the billing systems TelemetryPolicies name")
	flag.Parse()

	dsn := requireEnv("USAGE_INGEST_POSTGRES_DSN")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	store, err := metering.Open(ctx, dsn)
	if err != nil {
		log.Fatalf("connecting to postgres: %v", err)
	}
	defer func() { _ = store.Close() }()

	telemetryCfg := newTelemetryConfig()
	if *telemetryConfigDir != "" {
		telemetryCfg.reload(*telemetryConfigDir)
		go telemetryCfg.watch(ctx, *telemetryConfigDir, telemetryConfigReloadInterval)
		go sweepRetention(ctx, store, telemetryCfg, retentionSweepInterval)
		if *billingCredentialsDir != "" {
			go newBillingExporter(store, telemetryCfg, dirCredentials(*billingCredentialsDir)).run(ctx, *billingExportInterval)
		} else {
			log.Print("usage-ingest: -billing-credentials-dir unset, billing export disabled")
		}
	} else {
		log.Print("usage-ingest: -telemetry-config-dir unset, retention sweeping disabled")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/traces", handleTraces(store))
	mux.HandleFunc("/v1/decisions", handleDecisions(store, telemetryCfg))
	mux.HandleFunc("/v1/telemetry-settings", handleTelemetrySettings(telemetryCfg))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })

	srv := &http.Server{Addr: *addr, Handler: mux}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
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
			defer func() { _ = gz.Close() }()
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
		_, _ = w.Write(resp)
	}
}

// handleTelemetrySettings is GET /v1/telemetry-settings?agent=<key>: the settings this binary
// currently applies to an agent, as loaded from its mounted ConfigMap — what a decision post
// is gated on right now. For operators (and the e2e suite) asking "has the policy I just
// applied reached usage-ingest yet?"; the answer lags the ConfigMap by the kubelet's
// projection and the reload interval.
func handleTelemetrySettings(cfg *telemetryConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		agent := r.URL.Query().Get("agent")
		if agent == "" {
			http.Error(w, "agent query parameter required", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cfg.get(agent))
	}
}

// decisionStore is the Store method handleDecisions needs; narrowed so tests can fake it.
type decisionStore interface {
	InsertDecision(ctx context.Context, e decisionlog.Event) error
}

// handleDecisions is POST /v1/decisions: a JSON array of decisionlog.Event (or one object).
// Every record whose agent's resolved TelemetrySettings.DecisionLogs is true is stored; the
// rest are dropped and counted — TelemetryPolicy.spec.decisionLogs is enforced here and
// nowhere else, so the gateway hook and the guardians post every decision they make. Answers
// 202 with {"stored": n, "dropped": m}.
func handleDecisions(store decisionStore, cfg *telemetryConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
		if err != nil || len(body) > maxRequestBodyBytes {
			http.Error(w, "reading body", http.StatusBadRequest)
			return
		}
		var events []decisionlog.Event
		if err := json.Unmarshal(body, &events); err != nil {
			var one decisionlog.Event
			if err := json.Unmarshal(body, &one); err != nil {
				http.Error(w, "body must be a decision record or an array of them", http.StatusBadRequest)
				return
			}
			events = []decisionlog.Event{one}
		}
		stored, dropped, failed := 0, 0, 0
		for _, e := range events {
			if e.Agent == "" || e.Verdict == "" || e.Source == "" {
				http.Error(w, "each record needs agent, source and verdict", http.StatusBadRequest)
				return
			}
			if !cfg.get(e.Agent).DecisionLogs {
				dropped++
				continue
			}
			if e.Timestamp.IsZero() {
				e.Timestamp = time.Now().UTC()
			}
			if err := store.InsertDecision(r.Context(), e); err != nil {
				log.Printf("usage-ingest: decision insert failed for %s: %v", e.Agent, err)
				failed++
				continue
			}
			stored++
		}
		if dropped > 0 || failed > 0 {
			log.Printf("usage-ingest: decisions stored=%d dropped=%d (no decisionLogs on the agent's policy) failed=%d", stored, dropped, failed)
		}
		w.Header().Set("Content-Type", "application/json")
		if failed > 0 && stored == 0 {
			w.WriteHeader(http.StatusInternalServerError)
		} else {
			w.WriteHeader(http.StatusAccepted)
		}
		_ = json.NewEncoder(w).Encode(map[string]int{"stored": stored, "dropped": dropped, "failed": failed})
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

// envDuration reads a duration from the environment, falling back to def when unset or
// unparsable (the flag wins over both).
func envDuration(name string, def time.Duration) time.Duration {
	if v := os.Getenv(name); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func requireEnv(name string) string {
	v := os.Getenv(name)
	if v == "" {
		log.Fatalf("required env var %s is not set", name)
	}
	return v
}

// telemetryConfig holds the latest snapshot of per-agent metering.TelemetrySettings, read
// from a mounted telemetry-policies ConfigMap volume and periodically reloaded — see this
// file's own package doc for why a mounted directory, not a direct K8s API watch.
//
// SamplingPercent is carried through get() but has no consumer in this binary —
// deliberately: usage_events IS this operator's one billing-authoritative table
// (SumByAgent/SumBySession read it for real cost/quota attribution), so dropping rows here
// per samplingPercent would corrupt billing, not just trim observability volume. Sampling
// lives at the collector, on the separate export copy of the spans (TelemetryPolicy
// export.target=OTLP; pkg/metering/otelconfig). DecisionLogs gates POST /v1/decisions
// (handleDecisions); RetentionDays drives sweepRetention for both tables.
type telemetryConfig struct {
	mu       sync.RWMutex
	settings map[string]metering.TelemetrySettings
}

func newTelemetryConfig() *telemetryConfig {
	return &telemetryConfig{settings: map[string]metering.TelemetrySettings{}}
}

// get returns agent's resolved settings, falling back to metering.BuiltInTelemetrySettings
// when the ConfigMap has no entry for it yet (e.g. a brand-new agent the operator has not
// rendered yet, or the whole ConfigMap hasn't synced at startup) —
// never a zero-valued TelemetrySettings, for the identical reason
// TelemetryReconciler.resolve's own PolicyNotFound fallback isn't a zero value (see that
// function's doc): 0% sampling/0-day retention would be actively harmful, not neutral.
func (c *telemetryConfig) get(agent string) metering.TelemetrySettings {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if s, ok := c.settings[agent]; ok {
		return s
	}
	return metering.BuiltInTelemetrySettings
}

// agents returns every agent this config currently has an entry for — sweepRetention's
// iteration source, so it only ever sweeps agents the ConfigMap actually knows about.
func (c *telemetryConfig) agents() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]string, 0, len(c.settings))
	for agent := range c.settings {
		out = append(out, agent)
	}
	return out
}

// reload re-reads every file in dir into a fresh settings map and atomically swaps it in —
// a partial/failed read of one file logs and skips that agent rather than aborting the
// whole reload, so one malformed entry can't stall every other agent's config from ever
// refreshing again.
func (c *telemetryConfig) reload(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Printf("usage-ingest: reading telemetry config dir %s: %v", dir, err)
		return
	}

	next := make(map[string]metering.TelemetrySettings, len(entries))
	for _, entry := range entries {
		// A ConfigMap volume mount projects Kubernetes' own atomic-update bookkeeping
		// (a "..data" symlink and "..<timestamp>" directories) alongside the real keys —
		// found live (Aug 2026): treating those as agent entries logged a stream of
		// spurious "invalid JSON" warnings for paths that were never meant to be read
		// directly. Every real key this ConfigMap ever renders (see
		// internal/controller.TelemetryRenderReconciler) is a KeyAlias value
		// ("ma-<namespace>-<name>"), never dot-prefixed, so skipping dotfiles is safe.
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			log.Printf("usage-ingest: reading telemetry config entry %s: %v", entry.Name(), err)
			continue
		}
		var settings metering.TelemetrySettings
		if err := json.Unmarshal(raw, &settings); err != nil {
			log.Printf("usage-ingest: parsing telemetry config entry %s: %v", entry.Name(), err)
			continue
		}
		next[entry.Name()] = settings
	}

	c.mu.Lock()
	c.settings = next
	c.mu.Unlock()
}

// watch calls reload every interval until ctx is done — the hot-reload half of "usage-ingest
// hot-reloads telemetry-policies" (see this file's package doc).
func (c *telemetryConfig) watch(ctx context.Context, dir string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.reload(dir)
		}
	}
}

// sweepRetention runs the M16/D17 retention sweep every interval until ctx is done: for
// every agent telemetryCfg currently knows about, delete usage_events rows older than
// RetentionDays. An agent telemetryCfg has never seen (not yet in the ConfigMap) is simply
// not swept this pass — safer than guessing a retention window for an unknown agent.
func sweepRetention(ctx context.Context, store *metering.Store, cfg *telemetryConfig, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, agent := range cfg.agents() {
				settings := cfg.get(agent)
				cutoff := time.Now().AddDate(0, 0, -int(settings.RetentionDays))
				// An agent whose usage is billed keeps its unexported rows past retention: the
				// outbox is drained first, then retention applies.
				var deleted int64
				var err error
				if settings.Billing != nil {
					deleted, err = store.DeleteExportedOlderThan(ctx, agent, cutoff)
				} else {
					deleted, err = store.DeleteOlderThan(ctx, agent, cutoff)
				}
				if err != nil {
					log.Printf("usage-ingest: retention sweep failed for agent %s: %v", agent, err)
					continue
				}
				if deleted > 0 {
					log.Printf("usage-ingest: retention sweep deleted %d row(s) for agent %s older than %d day(s)", deleted, agent, settings.RetentionDays)
				}
				if deleted, err := store.DeleteDecisionsOlderThan(ctx, agent, cutoff); err != nil {
					log.Printf("usage-ingest: decision-log retention sweep failed for agent %s: %v", agent, err)
				} else if deleted > 0 {
					log.Printf("usage-ingest: retention sweep deleted %d decision(s) for agent %s older than %d day(s)", deleted, agent, settings.RetentionDays)
				}
			}
		}
	}
}
