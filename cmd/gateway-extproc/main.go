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

// Command gateway-extproc is the M15 agentgateway ext_proc hook — a separate binary/pod
// from the main operator (cmd/main.go), since it runs in agentgateway's own request path,
// not controller-runtime's manager loop. See pkg/gatewayextproc's package doc for the full
// design and why it fails open rather than closed.
//
// Provider registration below deliberately mirrors cmd/main.go's own logic — this is a
// SEPARATE OS process, so pkg/guardrails' registry (a package-level map) starts empty here
// regardless of what the operator registered; skipping this step would silently no-op
// every guardrail check as "provider not registered" for every agent.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller"
	"github.com/intutic/agent-idp/pkg/gatewayextproc"
	"github.com/intutic/agent-idp/pkg/guardrails"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"github.com/intutic/agent-idp/pkg/guardrails/nemoshim"
	"github.com/intutic/agent-idp/pkg/guardrails/presidio"
	"github.com/intutic/agent-idp/pkg/metering/callspan"
	"github.com/intutic/agent-idp/pkg/metering/decisionlog"
	"github.com/intutic/agent-idp/pkg/sessionrouter"
)

func main() {
	addr := flag.String("addr", ":50051", "address to listen on")
	// M5b: the session router — an HTTP reverse proxy for sandbox.scope=session agents —
	// listens next to the ext_proc gRPC server, in the same pod, so it sits in the operator's
	// namespace that every sandbox NetworkPolicy admits. Port 8080 = harness.Port, so the
	// gateway's existing backend-egress policy already allows it. Empty disables it.
	routerAddr := flag.String("router-addr", ":8080", "session router listen address (empty disables)")
	flag.Parse()

	// Without this, controller-runtime's default warning handler (invoked on every
	// apiserver Warning response header, e.g. deprecation notices) dumps a full goroutine
	// stack trace to stderr on its first use instead of logging normally — found live
	// (Aug 2026) the first time this binary's client.Create hit a Warning header. Mirrors
	// cmd/main.go's own ctrl.SetLogger call, minus the flag-based Options this binary has
	// no other reason to expose.
	ctrl.SetLogger(zap.New())

	if err := platformv1beta1.AddToScheme(scheme.Scheme); err != nil {
		log.Fatalf("gateway-extproc: adding scheme: %v", err)
	}

	cfg, err := ctrl.GetConfig()
	if err != nil {
		log.Fatalf("gateway-extproc: loading kubeconfig: %v", err)
	}
	// No cache/manager: this binary only ever does two point Gets per request (ManagedAgent,
	// GuardrailPolicy), not a watch/reconcile loop — a plain client keeps it a simple,
	// stateless process, matching pkg/gatewayextproc's own "no per-stream shared state"
	// design. A future milestone can add an informer-backed cache if direct-Get latency
	// or API server load becomes a real, measured problem.
	k8sClient, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		log.Fatalf("gateway-extproc: building client: %v", err)
	}

	registerProviders()

	lis, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("gateway-extproc: listening on %s: %v", *addr, err)
	}

	// Slice G: decision logs go to usage-ingest, which keeps them for the agents whose
	// TelemetryPolicy asks (decisionLogs). Unset records nothing.
	// Every A2A send forwarded to an agent is one span there, metered as a2a_calls.
	var decisions *decisionlog.Sink
	var calls *callspan.Sink
	if url := os.Getenv("USAGE_INGEST_URL"); url != "" {
		decisions = decisionlog.NewSink(strings.TrimRight(url, "/") + "/v1/decisions")
		defer decisions.Close()
		calls = callspan.NewSink(strings.TrimRight(url, "/") + "/v1/traces")
		defer calls.Close()
		log.Printf("gateway-extproc: decision logs and a2a calls posted to %s", url)
	}
	grpcServer := grpc.NewServer()
	extprocv3.RegisterExternalProcessorServer(grpcServer, &gatewayextproc.Server{
		Decisions: decisions,
		Calls:     calls,
		Resolver:  &controller.GatewayExtProcResolver{Client: k8sClient},
		Sessions:  &controller.GatewayExtProcSessionBroker{Client: k8sClient},
		// A request for an agent whose sandbox is suspended (spec.sandbox.hibernation=Suspend)
		// is its resume signal; the hook answers 503 + Retry-After until it is Ready again.
		Wake: &controller.GatewayExtProcWaker{Client: k8sClient},
		// M22: serve /a2a/<ns>/<name>/.well-known/agent-card.json from the agent's AgentCard.
		Cards: &controller.GatewayExtProcCardSource{Client: k8sClient},
		// M18/D15: optional — unset preserves this hook's pre-M18 HOLD behavior exactly
		// (see gatewayextproc.Server.ApprovalsAPIURL's own doc).
		ApprovalsAPIURL: os.Getenv("APPROVALS_API_URL"),
		// C5: a service account's verdict sent on its waiting task decides the approval.
		Verdicts: &controller.GatewayExtProcApprovalDecider{
			Client: k8sClient, Issuer: clusterIssuer(cfg), TrustedIssuers: splitList(os.Getenv("APPROVAL_TRUSTED_ISSUERS")),
		},
	})
	healthServer := health.NewServer()
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(grpcServer, healthServer)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	var routerServer *http.Server
	if *routerAddr != "" {
		router := &sessionrouter.Router{
			Resolver:     &controller.GatewayExtProcSessionEndpointResolver{Client: k8sClient},
			ReadyTimeout: envDuration("SESSION_ROUTER_READY_TIMEOUT", 20*time.Second),
			// Every routed turn refreshes the session's idle TTL (the last-activity annotation
			// the AgentSession reconciler anchors the claim's shutdownTime on).
			Activity: &controller.GatewayExtProcSessionActivityRecorder{Client: k8sClient},
			// A task the router sees start keeps its session active until it sees it end; the
			// verifier asks about each such task once a minute, for the ones no one watched end.
			Tasks: &controller.GatewayExtProcSessionTaskRecorder{Client: k8sClient},
		}
		go (&controller.GatewayExtProcTaskVerifier{Client: k8sClient, Check: router.CheckTasks}).Run(ctx)
		// C9: push notifications, delivered by one replica (a Lease); any replica answers the
		// push-config calls. PUSH_ALLOW_CIDRS names the cluster-side receivers it may call.
		allow, err := parseCIDRs(os.Getenv("PUSH_ALLOW_CIDRS"))
		if err != nil {
			log.Fatalf("gateway-extproc: PUSH_ALLOW_CIDRS: %v", err)
		}
		router.Push = &sessionrouter.Push{Store: &controller.GatewayExtProcPushStore{Client: k8sClient}, AllowCIDRs: allow,
			Leading: leadPushDelivery(ctx, cfg)}
		go router.Push.Run(ctx, router, 15*time.Second)
		// Item 3: kagent 1.0 conversations are kagent Sessions reached over A2A gRPC on the kagent
		// controller; the bridge dials lazily and only matters on that path.
		if ep := os.Getenv("KAGENT_GRPC_ENDPOINT"); ep != "" {
			router.Bridge = &sessionrouter.A2ABridge{Endpoint: ep, Principal: os.Getenv("KAGENT_PRINCIPAL")}
		}
		// P7: the cluster's service-account signing keys, for the gateway's JWT policy.
		clientset, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			log.Fatalf("gateway-extproc: building clientset: %v", err)
		}
		mux := http.NewServeMux()
		mux.Handle(gatewayextproc.JWKSRelayPath, &gatewayextproc.JWKSRelay{TTL: time.Minute, Fetch: func(ctx context.Context) ([]byte, error) {
			return clientset.Discovery().RESTClient().Get().AbsPath("/openid/v1/jwks").DoRaw(ctx)
		}})
		mux.Handle("/", router)
		routerServer = &http.Server{Addr: *routerAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			log.Printf("gateway-extproc: session router listening on %s", *routerAddr)
			if err := routerServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Fatalf("gateway-extproc: session router: %v", err)
			}
		}()
	}

	go func() {
		<-ctx.Done()
		log.Print("gateway-extproc: shutting down")
		if routerServer != nil {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = routerServer.Shutdown(shutdownCtx)
		}
		grpcServer.GracefulStop()
	}()

	log.Printf("gateway-extproc listening on %s", *addr)
	if err := grpcServer.Serve(lis); err != nil {
		log.Fatalf("gateway-extproc: Serve: %v", err)
	}
}

// envDuration reads a Go duration from the environment, falling back to def when unset or
// unparsable (logged, never fatal — a typo must not take the router down).
func envDuration(name string, def time.Duration) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		log.Printf("gateway-extproc: ignoring %s=%q: %v", name, v, err)
		return def
	}
	return d
}

// registerProviders mirrors cmd/main.go's registration exactly — see that file's own
// comments for why presidio/nemo are conditionally registered (only when their backing
// service is actually configured) while intutic always is.
func registerProviders() {
	guardrails.Register(intuticshim.ProviderName, func() guardrails.Provider {
		return &intuticshim.Intutic{Image: os.Getenv("GUARDIAN_IMAGE")}
	})
	if analyzerURL, anonymizerURL := os.Getenv("PRESIDIO_ANALYZER_URL"), os.Getenv("PRESIDIO_ANONYMIZER_URL"); analyzerURL != "" && anonymizerURL != "" {
		guardrails.Register(presidio.ProviderName, func() guardrails.Provider {
			return &presidio.Presidio{AnalyzerURL: analyzerURL, AnonymizerURL: anonymizerURL}
		})
	}
	if os.Getenv("NEMO_SHIM_ENABLED") == "true" {
		guardrails.Register(nemoshim.ProviderName, func() guardrails.Provider {
			return &nemoshim.NemoShim{}
		})
	}
}

// clusterIssuer answers the cluster's service-account token issuer, from its OpenID discovery
// document, once it has read it.
func clusterIssuer(cfg *rest.Config) func(ctx context.Context) (string, error) {
	var (
		mu     sync.Mutex
		issuer string
	)
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if issuer != "" {
			return issuer, nil
		}
		cs, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return "", err
		}
		raw, err := cs.Discovery().RESTClient().Get().AbsPath("/.well-known/openid-configuration").DoRaw(ctx)
		if err != nil {
			return "", err
		}
		var doc struct {
			Issuer string `json:"issuer"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil || doc.Issuer == "" {
			return "", fmt.Errorf("the cluster's OpenID discovery document names no issuer: %v", err)
		}
		issuer = doc.Issuer
		return issuer, nil
	}
}

// parseCIDRs reads a comma-separated list of CIDRs.
func parseCIDRs(list string) ([]*net.IPNet, error) {
	var out []*net.IPNet
	for c := range strings.SplitSeq(list, ",") {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// leadPushDelivery runs for the Lease that makes one replica the one delivering push
// notifications, and answers whether this replica holds it. Without POD_NAMESPACE (outside a
// cluster) this replica always delivers.
func leadPushDelivery(ctx context.Context, cfg *rest.Config) func() bool {
	ns := os.Getenv("POD_NAMESPACE")
	if ns == "" {
		return nil
	}
	id, _ := os.Hostname()
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		log.Fatalf("gateway-extproc: building the push lease client: %v", err)
	}
	var leading atomic.Bool
	lock := &resourcelock.LeaseLock{LeaseMeta: metav1.ObjectMeta{Name: "agentidp-gateway-push", Namespace: ns},
		Client: cs.CoordinationV1(), LockConfig: resourcelock.ResourceLockConfig{Identity: id}}
	// RunOrDie returns once the lease is lost (an API server too slow to renew it, say): stand for it
	// again, or this replica would never deliver again, and with one replica no one would.
	go campaign(ctx, time.Second, func(ctx context.Context) {
		leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
			Lock: lock, LeaseDuration: 30 * time.Second, RenewDeadline: 20 * time.Second, RetryPeriod: 5 * time.Second, ReleaseOnCancel: true,
			Callbacks: leaderelection.LeaderCallbacks{
				OnStartedLeading: func(context.Context) {
					leading.Store(true)
					log.Print("gateway-extproc: delivering push notifications")
				},
				OnStoppedLeading: func() {
					leading.Store(false)
					log.Print("gateway-extproc: lost the push lease; standing for it again")
				},
			},
		})
	})
	return leading.Load
}

// campaign runs run again, pause after each return, until ctx ends.
func campaign(ctx context.Context, pause time.Duration, run func(context.Context)) {
	for ctx.Err() == nil {
		run(ctx)
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}

// splitList reads a comma-separated environment value, dropping blanks.
func splitList(v string) []string {
	var out []string
	for item := range strings.SplitSeq(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}
