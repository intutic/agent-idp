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

// Command memory-mcp is M20's memory MCP tool — a single shared, stateless MCP
// (Streamable HTTP) server every MemoryBinding reaches agents through, one path-scoped
// route per binding: POST /mcp/{namespace}/{binding}. Unlike cmd/a2acaller (deliberately
// zero Kubernetes client, matching guardian's D15 trust-boundary posture — see that
// binary's own doc), this service genuinely needs one: the URL path alone identifies WHICH
// MemoryBinding a call is for, and this binary resolves that binding's own resolved schema,
// least-privilege credential (its own projected "<binding>-memory" Secret — never the
// class's own admin credential), and dlpPolicyRef entirely from live cluster state, the
// same "read your own identity from the cluster, hold a real credential" trust posture
// pkg/gatewayextproc's own resolver already established. Per-binding least-privilege
// database access is unchanged: this binary is a thin, generic bridge between MCP tool
// calls and whatever role MemoryBindingReconciler already provisioned — it holds no
// standing DB privilege beyond what that role itself grants.
//
// v1 scope, documented honestly: memory_write/memory_read/memory_search operate on plain
// text payloads via memory_search's own ILIKE substring match — there is no
// embedding-generation integration in this milestone, so every row's own "embedding" column
// is left NULL. Real vector similarity search is a real, later capability this binary's own
// schema (pkg/memory/pgvector's "vectors" table) is already shaped for, not something this
// milestone claims to deliver.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/spiffe/go-spiffe/v2/spiffetls/tlsconfig"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
)

func main() {
	if err := platformv1beta1.AddToScheme(scheme.Scheme); err != nil {
		log.Fatalf("memory-mcp: adding scheme: %v", err)
	}

	cfg, err := ctrl.GetConfig()
	if err != nil {
		log.Fatalf("memory-mcp: loading kubeconfig: %v", err)
	}
	// No cache/manager, matching cmd/gateway-extproc's identical precedent and doc: every
	// request does a handful of point Gets (MemoryBinding, its credential Secret, and
	// optionally a GuardrailPolicy) — a plain client keeps this a simple, stateless
	// process with no watch/reconcile loop to run.
	k8sClient, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		log.Fatalf("memory-mcp: building client: %v", err)
	}

	// Registration mirrors cmd/main.go/cmd/gateway-extproc's own identical pattern: this is
	// a separate OS process, so pkg/guardrails' registry starts empty here regardless of
	// what the operator registered.
	guardrails.Register(intuticshim.ProviderName, func() guardrails.Provider {
		return &intuticshim.Intutic{Image: os.Getenv("GUARDIAN_IMAGE")}
	})

	store := &memoryStore{client: k8sClient, conns: map[string]*bindingConn{}}
	defer store.closeAll()

	healthz := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	// The plaintext listener requires each binding's own bearer (auth.go); the SPIFFE
	// listener's caller is authorized by its SVID instead.
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthz)
	mux.HandleFunc("POST /mcp/{namespace}/{binding}", requireBindingToken(k8sClient, handleMCP(store)))
	mtlsMux := http.NewServeMux()
	mtlsMux.HandleFunc("/healthz", healthz)
	mtlsMux.HandleFunc("POST /mcp/{namespace}/{binding}", handleMCP(store))

	srv := &http.Server{Addr: ":8080", Handler: mux}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// M21: optional SPIFFE mTLS listener — see mtls.go's doc.
	var mtlsSrv *http.Server
	if os.Getenv(envSpiffeSocket) != "" {
		authorizer, err := parseAuthorizedIDs(os.Getenv(envMTLSAuthorizedID))
		if err != nil {
			log.Fatalf("memory-mcp: %v", err)
		}
		// NewX509Source reads SPIFFE_ENDPOINT_SOCKET itself and blocks until the first SVID
		// arrives; it keeps the SVID and trust bundle current in the background afterwards,
		// so rotation needs no restart and no code here.
		source, err := workloadapi.NewX509Source(ctx)
		if err != nil {
			log.Fatalf("memory-mcp: fetching X.509-SVID from the Workload API: %v", err)
		}
		defer func() { _ = source.Close() }()
		addr := os.Getenv(envMTLSAddr)
		if addr == "" {
			addr = defaultMTLSAddr
		}
		mtlsSrv = &http.Server{Addr: addr, Handler: mtlsMux, TLSConfig: tlsconfig.MTLSServerConfig(source, source, authorizer)}
		go func() {
			log.Printf("memory-mcp mTLS listening on %s", addr)
			if err := mtlsSrv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
				log.Fatalf("memory-mcp: mTLS ListenAndServeTLS: %v", err)
			}
		}()
	}

	go func() {
		<-ctx.Done()
		log.Print("memory-mcp: shutting down")
		_ = srv.Close()
		if mtlsSrv != nil {
			_ = mtlsSrv.Close()
		}
	}()

	log.Print("memory-mcp listening on :8080")
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("memory-mcp: ListenAndServe: %v", err)
	}
}
