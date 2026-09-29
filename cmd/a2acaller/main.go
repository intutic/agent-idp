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

// Command a2acaller is M19's one-step-per-pod A2A client: pkg/agentworkflow's compiler
// renders one Argo DAG task per AgentWorkflow step, each running this image (Argo's own
// templating engine fills in this binary's flags from that task's own inputs.parameters —
// see pkg/agentworkflow's buildRunAgentTemplate). It POSTs a single A2A "message/send"
// JSON-RPC call against the shared gateway, polls to a terminal task state if the response
// isn't already final, and writes the plain-text result to --output-path as the DAG task's
// own Argo output parameter.
//
// Deliberately NOT a Kubernetes client of any kind — no kubeconfig, no client-go import —
// matching guardian's own D15 trust-boundary posture (see pkg/guardrails/intuticshim's
// package doc): everything this binary needs arrives via CLI flags Argo itself renders, and
// everything it reports leaves via the one file Argo itself reads back. Cost/session
// attribution for a workflow step is NOT this binary's concern either — the
// AgentWorkflowReconciler derives a step's session identity deterministically (the same
// sha256(contextID)-based naming the gateway's own session broker uses) and reads real cost
// from pkg/metering's existing SumBySession, reusing the M9/M16 metering pipeline rather
// than having this binary invent its own cost computation from token counts it has no
// pricing table to convert.
//
// Idempotency (the plan's own contract): --context-id is the SAME deterministic value
// (pkg/agentworkflow.TaskID: "awf-<workflow-uid>-<step-name>") on every retried pod for the
// SAME step. This binary reuses it as BOTH the A2A contextId (so a retry's session-broker
// resolution lands on the exact same AgentSession) AND the message's own messageId (so a
// framework that de-duplicates repeated messageIds within one context — the one client-
// controllable idempotency signal A2A's own wire protocol actually offers, see this
// binary's own doc on message/send's params) has a real signal to work with. This is a
// best-effort, framework-dependent guarantee, not a protocol-guaranteed one — documented
// honestly rather than oversold, and worth confirming empirically against whatever backend
// A2A implementations are actually deployed (kagent's ADK, first-party harnesses) rather
// than assumed.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// defaultPollInterval/defaultOverallTimeout bound this binary's own polling loop —
// belt-and-suspenders alongside Argo's own activeDeadlineSeconds (which pkg/agentworkflow's
// compiled template already sets from the step's own timeoutSeconds and is the PRIMARY
// enforcement — Argo kills the whole pod on breach); this binary's own timeout exists so a
// backend that accepts the call but never resolves the task doesn't spin this process
// forever between activeDeadlineSeconds checks.
const (
	defaultPollInterval    = 2 * time.Second
	defaultOverallTimeout  = 15 * time.Minute
	defaultHTTPCallTimeout = 30 * time.Second
)

func main() {
	gatewayName := flag.String("gateway-name", "", "shared gateway Service name")
	gatewayNamespace := flag.String("gateway-namespace", "", "shared gateway Service namespace")
	agentNamespace := flag.String("agent-namespace", "", "target ManagedAgent's namespace")
	agentRef := flag.String("agent-ref", "", "target ManagedAgent's name")
	input := flag.String("input", "", "the step's own prompt/task text")
	contextID := flag.String("context-id", "", "deterministic A2A contextId/messageId (pkg/agentworkflow.TaskID)")
	outputPath := flag.String("output-path", "/tmp/output.json", "where to write the final text result")
	tokenFile := flag.String("token-file", "", "file holding the bearer token the gateway requires (a projected service-account token)")
	flag.Parse()

	for name, v := range map[string]string{
		"gateway-name": *gatewayName, "gateway-namespace": *gatewayNamespace,
		"agent-namespace": *agentNamespace, "agent-ref": *agentRef, "context-id": *contextID,
	} {
		if v == "" {
			log.Fatalf("a2acaller: -%s is required", name)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), defaultOverallTimeout)
	defer cancel()
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	client := &a2aClient{
		baseURL:    endpoint(*gatewayName, *gatewayNamespace, *agentNamespace, *agentRef),
		httpClient: &http.Client{Timeout: defaultHTTPCallTimeout},
		tokenFile:  *tokenFile,
	}

	text, err := client.run(ctx, *contextID, *input)
	if err != nil {
		log.Fatalf("a2acaller: %v", err)
	}

	if err := os.WriteFile(*outputPath, []byte(text), 0o644); err != nil {
		log.Fatalf("a2acaller: writing output to %s: %v", *outputPath, err)
	}
	log.Printf("a2acaller: wrote %d bytes to %s", len(text), *outputPath)
}

// endpoint mirrors pkg/gateway.Endpoint/AgentPath exactly (duplicated, not imported: this
// binary intentionally stays free of this module's own controller-runtime-heavy dependency
// graph, matching every other Argo-pod-facing binary's minimalism) — the one gateway URL
// every ManagedAgent invocation crosses, regardless of harness type (D14).
func endpoint(gatewayName, gatewayNamespace, agentNamespace, agentName string) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local/a2a/%s/%s/", gatewayName, gatewayNamespace, agentNamespace, agentName)
}
