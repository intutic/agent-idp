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

// Command guardian is the M6 guardrail sidecar/egress-gateway binary — a thin entrypoint
// wiring flags and env vars to pkg/guardrails/intuticshim, which holds all real logic (see
// that package's doc for the full design). Two modes, selected by -mode:
//
//   - sidecar (default): a localhost reverse proxy in front of the model backend, with a
//     hot-reloadable config file (fsnotify-watched) for the kill-switch/DLP settings.
//   - egress-gateway: a CONNECT forward proxy enforcing an FQDN allowlist for tool-call
//     egress, config supplied once at startup (no hot reload — see the -egress-allow flag).
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/metering/callspan"
	"github.com/intutic/agent-idp/pkg/metering/decisionlog"
)

func main() {
	mode := flag.String("mode", "sidecar", "sidecar | egress-gateway")
	addr := flag.String("addr", fmt.Sprintf(":%d", intuticshim.SidecarPort), "address to listen on")
	configPath := flag.String("config", intuticshim.ConfigMountPath+"/"+intuticshim.ConfigFileName,
		"path to guardian.yaml (sidecar mode; hot-reloaded on change)")
	egressAllow := flag.String("egress-allow", "", "comma-separated FQDN allowlist (egress-gateway mode)")
	egressDefaultPolicy := flag.String("egress-default-policy", "deny", "deny | allow (egress-gateway mode)")
	vendor := vendorFiles{}
	flag.StringVar(&vendor.caCert, "egress-ca-cert", "", "the agent's egress CA certificate, for intercepting its vendor's hosts (egress-gateway mode)")
	flag.StringVar(&vendor.caKey, "egress-ca-key", "", "the egress CA's key (egress-gateway mode)")
	flag.StringVar(&vendor.credential, "vendor-credential", "", "the vendor's API key file (egress-gateway mode)")
	flag.Parse()

	switch *mode {
	case "sidecar":
		runSidecar(*addr, *configPath)
	case "egress-gateway":
		runEgressGateway(*addr, *egressAllow, *egressDefaultPolicy, *configPath, vendor)
	default:
		log.Fatalf("unknown -mode %q: want sidecar or egress-gateway", *mode)
	}
}

// runSidecar starts the reverse-proxy sidecar. Required env vars (see
// KagentModelReconciler/SandboxReconciler's virtual-key wiring, which is what populates
// these on the injected container — see the pod-mutating webhook):
//   - GUARDIAN_UPSTREAM_BASE_URL: where to forward requests (e.g. LiteLLM's endpoint)
//   - GUARDIAN_UPSTREAM_API_KEY: the real credential to swap into every forwarded request
//
// Optional (M18/D15 durable-approval path — see pkg/guardrails/intuticshim.Proxy's
// ApprovalsAPIURL doc; all three unset preserves this binary's original pre-M18 behavior
// exactly):
//   - GUARDIAN_APPROVALS_API_URL: the operator's ApprovalsAPIServer base URL
//   - GUARDIAN_NAMESPACE, GUARDIAN_AGENT_NAME: this ManagedAgent's own identity
//
// Optional (provider intutic-proxy, where GUARDIAN_UPSTREAM_BASE_URL is the Intutic proxy):
//   - GUARDIAN_INTUTIC_RELAY_UPSTREAM_URL: the model router, which the relay on
//     intuticshim.IntuticRelayURL forwards the Intutic proxy's calls to
func runSidecar(addr, configPath string) {
	upstreamBaseURL := requireEnv("GUARDIAN_UPSTREAM_BASE_URL")
	upstreamAPIKey := requireEnv("GUARDIAN_UPSTREAM_API_KEY")

	cfg, err := loadConfig(configPath)
	if err != nil {
		log.Fatalf("loading initial config from %s: %v", configPath, err)
	}

	proxy := intuticshim.NewProxy(upstreamBaseURL, upstreamAPIKey, cfg)
	defer wireProxy(proxy)()
	watchConfig(configPath, proxy.SetConfig)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := proxy.IntuticReady(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		healthzHandler(w, r)
	})
	mux.Handle("/", proxy)

	if router := os.Getenv("GUARDIAN_INTUTIC_RELAY_UPSTREAM_URL"); router != "" {
		relay := strings.TrimPrefix(intuticshim.IntuticRelayURL, "http://")
		go serve(relay, proxy.IntuticRelay(router))
		log.Printf("guardian: relaying the Intutic proxy's calls on %s to %s", relay, router)
	}
	log.Printf("guardian sidecar listening on %s, forwarding to %s, config %s", addr, upstreamBaseURL, configPath)
	serve(addr, mux)
}

// wireProxy gives proxy the agent's identity from the environment: the durable-approval path
// (GUARDIAN_APPROVALS_API_URL, GUARDIAN_NAMESPACE, GUARDIAN_AGENT_NAME) and, Slice G, decision
// logs posted to usage-ingest (GUARDIAN_DECISION_LOG_URL, GUARDIAN_TENANT), which keeps them if
// the agent's TelemetryPolicy asks. Posting never blocks a call (decisionlog.Sink). The returned
// func flushes the sink.
func wireProxy(proxy *intuticshim.Proxy) (closeSink func()) {
	proxy.ApprovalsAPIURL = os.Getenv("GUARDIAN_APPROVALS_API_URL")
	proxy.Namespace = os.Getenv("GUARDIAN_NAMESPACE")
	proxy.AgentName = os.Getenv("GUARDIAN_AGENT_NAME")
	if proxy.ApprovalsAPIURL != "" {
		log.Printf("guardian: durable-approval path enabled via %s", proxy.ApprovalsAPIURL)
	}
	url := os.Getenv("GUARDIAN_DECISION_LOG_URL")
	if url == "" || proxy.Namespace == "" || proxy.AgentName == "" {
		return func() {}
	}
	sink := decisionlog.NewSink(url)
	agent, tenant := decisionlog.AgentKey(proxy.Namespace, proxy.AgentName), os.Getenv("GUARDIAN_TENANT")
	proxy.AuditFunc = func(e intuticshim.AuditEvent) {
		log.Printf("guardian audit: rule=%s verdict=%s direction=%s session=%q reason=%q", e.Rule, e.Verdict, e.Direction, e.Session, e.Reason)
		sink.Record(decisionlog.Event{
			Tenant: tenant, Agent: agent, Session: e.Session, Source: decisionlog.SourceGuardian,
			Direction: e.Direction, Rule: e.Rule, Verdict: e.Verdict, Reason: e.Reason,
		})
	}
	log.Printf("guardian: decision logs posted to %s", url)
	return sink.Close
}

// meterVendor posts each request ic relays to the vendor to usage-ingest as one span
// (GUARDIAN_USAGE_URL), metered as vendor_requests and vendor_bytes for the agent. Posting never
// blocks the request (callspan.Sink). The returned func flushes the sink.
func meterVendor(ic *intuticshim.Interceptor) (closeSink func()) {
	url, ns, name := os.Getenv("GUARDIAN_USAGE_URL"), os.Getenv("GUARDIAN_NAMESPACE"), os.Getenv("GUARDIAN_AGENT_NAME")
	if url == "" || ns == "" || name == "" {
		return func() {}
	}
	sink := callspan.NewSink(url)
	agent, tenant := decisionlog.AgentKey(ns, name), os.Getenv("GUARDIAN_TENANT")
	ic.Meter = func(c intuticshim.VendorCall) {
		sink.Record(callspan.Call{Agent: agent, Tenant: tenant, Session: c.Session, Vendor: c.Vendor, Method: c.Method, Bytes: c.BytesOut + c.BytesIn})
	}
	log.Printf("guardian egress-gateway: vendor traffic metered to %s", url)
	return sink.Close
}

// vendorFiles are where the egress gateway finds what intercepting a vendor's hosts needs:
// the agent's CA and the vendor's key (the operator mounts them from Secrets).
type vendorFiles struct{ caCert, caKey, credential string }

// runEgressGateway starts the CONNECT forward proxy. allowCSV is a comma-separated FQDN
// allowlist (exact hostnames or "*.suffix" wildcards) — sourced from a flag rather than the
// hot-reloadable config file mechanism sidecar mode uses, since the gateway is a shared,
// cluster-wide Deployment (one process serving every tenant) rather than a per-agent
// sidecar; re-rendering its allowlist is a rollout, not a live reload, until a real
// multi-tenant config story lands.
func runEgressGateway(addr, allowCSV, defaultPolicy, configPath string, vendor vendorFiles) {
	var allow []string
	for h := range strings.SplitSeq(allowCSV, ",") {
		if h = strings.TrimSpace(h); h != "" {
			allow = append(allow, h)
		}
	}

	gw := &intuticshim.EgressGateway{Allow: allow, DefaultPolicy: defaultPolicy}
	// The per-agent guardian Deployment runs this mode against the same mounted guardian.yaml
	// the model proxy reads (Config.Egress), hot-reloaded on edit; the flags remain for a
	// standalone gateway with no config file.
	if cfg, err := loadConfig(configPath); err == nil {
		gw.SetConfig(cfg)
		allow, defaultPolicy = cfg.Egress.Allow, cfg.Egress.DefaultPolicy
		apply := gw.SetConfig
		// A vendor-hosted model's gateway: it intercepts the vendor's hosts (Config.Vendor) with
		// the agent's CA, running each call through the same pipeline as the model proxy.
		if vendor.caCert != "" {
			ic := &intuticshim.Interceptor{CertFile: vendor.caCert, KeyFile: vendor.caKey, CredentialFile: vendor.credential,
				Proxy: intuticshim.NewProxy("", "", cfg)}
			defer wireProxy(ic.Proxy)()
			defer meterVendor(ic)()
			ic.SetConfig(cfg)
			gw.Interceptor = ic
			apply = func(c intuticshim.Config) { gw.SetConfig(c); ic.SetConfig(c) }
			log.Printf("guardian egress-gateway: intercepting vendor hosts with the CA in %s", vendor.caCert)
		}
		watchConfig(configPath, apply)
	} else {
		log.Printf("guardian egress-gateway: no config at %s (%v); using -egress-allow/-egress-default-policy", configPath, err)
	}
	// Not a ServeMux: Go's mux matches CONNECT requests on a path they do not have (the
	// request-target is host:port), so "/" never matched and every tunnel got the mux's 404 —
	// found live in the first A3 lane. CONNECT goes to the gateway, /healthz to the probe, a
	// vendor-hosted agent's Intutic gates to their routes (its sandbox has no guardian sidecar),
	// anything else is refused as the gateway itself would.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodConnect:
			gw.ServeHTTP(w, r)
		case r.URL.Path == "/healthz":
			healthzHandler(w, r)
		case gw.Interceptor != nil && !r.URL.IsAbs() && gw.Interceptor.Proxy.ServeGates(w, r):
		default:
			http.Error(w, "egress gateway only handles CONNECT", http.StatusMethodNotAllowed)
		}
	})

	log.Printf("guardian egress-gateway listening on %s, %d allowlisted FQDN pattern(s), default=%s",
		addr, len(allow), defaultPolicy)
	serve(addr, handler)
}

func healthzHandler(w http.ResponseWriter, r *http.Request) {
	if err := intuticshim.HealthCheck(r.Context()); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func loadConfig(path string) (intuticshim.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return intuticshim.Config{}, err
	}
	return intuticshim.UnmarshalConfig(data)
}

// watchConfig starts an fsnotify watcher on configPath's directory (Kubernetes ConfigMap
// volumes are updated via an atomic symlink swap, which fsnotify only reliably observes by
// watching the containing directory, not the file itself) and hot-swaps proxy's config on
// every write/create event. Logs and continues past a transient parse error (e.g. a
// half-written file mid-swap) rather than crashing the sidecar over a config typo.
func watchConfig(configPath string, apply func(intuticshim.Config)) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		log.Printf("guardian: config hot-reload disabled, fsnotify watcher failed: %v", err)
		return
	}

	dir := configDir(configPath)
	if err := watcher.Add(dir); err != nil {
		log.Printf("guardian: config hot-reload disabled, watching %s failed: %v", dir, err)
		_ = watcher.Close()
		return
	}

	go func() {
		for event := range watcher.Events {
			if event.Op&(fsnotify.Write|fsnotify.Create) == 0 {
				continue
			}
			cfg, err := loadConfig(configPath)
			if err != nil {
				log.Printf("guardian: config reload from %s failed, keeping previous config: %v", configPath, err)
				continue
			}
			apply(cfg)
			log.Printf("guardian: reloaded config from %s", configPath)
		}
	}()
}

func configDir(path string) string {
	idx := strings.LastIndex(path, "/")
	if idx < 0 {
		return "."
	}
	return path[:idx]
}

func requireEnv(name string) string {
	v := os.Getenv(name)
	if v == "" {
		log.Fatalf("guardian: required env var %s is not set", name)
	}
	return v
}

// serve runs an http.Server on addr until SIGTERM/SIGINT, then shuts it down gracefully —
// the same signal-driven lifecycle every other binary in this repo uses (see
// ctrl.SetupSignalHandler in cmd/main.go), reimplemented directly here since this binary
// has no controller-runtime manager to provide it.
func serve(addr string, handler http.Handler) {
	srv := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("guardian: ListenAndServe: %v", err)
		}
	}()

	<-ctx.Done()
	log.Print("guardian: shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("guardian: graceful shutdown failed: %v", err)
	}
}
