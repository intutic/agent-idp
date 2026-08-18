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

// Command nemo-shim is a thin HTTP wrapper around pkg/guardrails/nemoshim's heuristic
// prompt-injection detector — the standalone Deployment guardian's proxy delegates to when
// a GuardrailPolicy sets promptInjection.enabled with a "nemo.shimUrl" providerConfig entry
// (see pkg/guardrails/intuticshim/nemo.go and pkg/guardrails/nemoshim's package doc for why
// this is a documented heuristic stand-in, not a deployment of the real NeMo Guardrails
// project).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/ishangupta-ds/agent-idp/pkg/guardrails/nemoshim"
)

// detectRequest/detectResponse mirror intuticshim's nemoDetectRequest/nemoDetectResponse
// wire contract (unexported in that package — this is an independently maintained copy of
// the same field names, the same tradeoff guardian's own forward() and mockllm's server
// already accept elsewhere in this codebase for a small wire-shape pair).
type detectRequest struct {
	Text string `json:"text"`
}

type detectResponse struct {
	Detected bool    `json:"detected"`
	Score    float64 `json:"score"`
	Rule     string  `json:"rule,omitempty"`
}

func main() {
	addr := flag.String("addr", ":8090", "address to listen on")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthzHandler)
	mux.HandleFunc("/detect", detectHandler)

	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	go func() {
		log.Printf("nemo-shim listening on %s", *addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("nemo-shim: ListenAndServe: %v", err)
		}
	}()

	<-ctx.Done()
	log.Print("nemo-shim: shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("nemo-shim: graceful shutdown failed: %v", err)
	}
}

func healthzHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func detectHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req detectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("decoding request: %v", err), http.StatusBadRequest)
		return
	}

	matches := nemoshim.ScanPromptInjection([]byte(req.Text))
	resp := detectResponse{Detected: len(matches) > 0}
	if len(matches) > 0 {
		resp.Rule = matches[0].Rule
		resp.Score = 1.0
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
