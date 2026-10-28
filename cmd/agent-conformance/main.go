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

// Command agent-conformance checks a live agent endpoint against the Agent Runtime Contract
// (docs/spec/agent-runtime-contract.md). It exits 1 when any MUST requirement fails.
//
//	agent-conformance --url http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/team-a/planner/
//
// With --posture it checks a running sandbox in the cluster its kubeconfig names instead: the
// posture its pod runs under (ARC-19) and what it can reach (ARC-20).
//
//	agent-conformance --posture team-a/planner-session-1a2b-sandbox --refuse 10.244.1.7:8080
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/intutic/agent-idp/pkg/harness/conformance"
)

// runPosture runs the in-cluster checks when --posture asks (posture.go; the flattened
// standard-library checker has none), answering the exit code and whether it ran.
var runPosture func(timeout time.Duration) (int, bool)

func main() {
	url := flag.String("url", "", "agent base URL (ending in /), e.g. its gateway endpoint")
	expectedURL := flag.String("expect-card-url", "", "URL the agent card must advertise (default: --url)")
	timeout := flag.Duration("timeout", 2*time.Minute, "overall timeout")
	modelLog := flag.String("model-log", "", "request log of the model the harness calls (mockllm's /debug/requests): checks ARC-11")
	toolEcho := flag.String("tool-echo", "", "prefix of the bound echo tool's result (mock-mcp-echo, mock-utcp-echo): checks ARC-10")
	forbidden := flag.String("forbidden-tools", "", "comma-separated tools the bound server offers but TOOL_<NAME>_TOOLS leaves out: checks ARC-10b")
	grpcAddr := flag.String("grpc-addr", "", "host:port to dial for ARC-13 instead of the gRPC address the card lists")
	a2aVersions := flag.String("a2a-versions", "",
		"comma-separated A2A versions the harness answers (1.0, 0.3), as its HarnessClass declares: check it in those only (default: both)")
	tokenFile := flag.String("token-file", "",
		"file holding the bearer the platform's gateway requires of callers (e.g. kubectl create token <sa> --audience agentidp-gateway)")
	slowPrompt := flag.String("slow-prompt", "",
		"a prompt whose turn the model holds (mockllm's \"mockllm-slow-60\"): checks ARC-15, cancelling a task mid-turn")
	restartCmd := flag.String("restart-cmd", "",
		"a shell command that restarts the harness with its workspace kept (docker restart <name>): checks ARC-21, a finished task outlives the restart")
	long := flag.Duration("long", 0,
		"checks ARC-16 with mockllm holding the model's answer this long (e.g. 11m, past the old ten-minute CLI cap); give -timeout room for it")
	held := flag.Duration("held", 0,
		"checks ARC-18 with mockllm holding the model call this long as the guardian holds one for approval (a streamed call kept alive with SSE comments)")
	refuseCmd := flag.String("refuse-cmd", "",
		"a shell command that puts in force a policy refusing the tool $ARC_REFUSED_TOOL names "+
			"(an intutic-proxy SOP denying it, the proxy restarted), or, $ARC_REFUSED_ARG set, its calls whose "+
			"arguments contain that (a catalog's call tool): checks ARC-22, with the reverse tool bound")
	refusedAtGate := flag.Bool("refused-at-gate", false,
		"with -refuse-cmd, the policy is held at Intutic's tool-call gate (an SOP's review_before): checks ARC-23 instead")
	refusedShell := flag.Bool("refused-shell", false,
		"with -refuse-cmd, the harness's own shell tool is held at its hook gate ($ARC_REFUSED_TOOL its name): checks ARC-24 instead")
	flag.Parse()
	if runPosture != nil {
		if code, ran := runPosture(*timeout); ran {
			os.Exit(code)
		}
	}
	if *url == "" {
		fmt.Fprintln(os.Stderr, "--url or --posture is required")
		os.Exit(2)
	}
	if *expectedURL == "" {
		*expectedURL = *url
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	opts := conformance.Options{ExpectedURL: *expectedURL, ModelLogURL: *modelLog, ToolEcho: *toolEcho, GRPCAddr: *grpcAddr}
	if *a2aVersions != "" {
		opts.A2AVersions = strings.Split(*a2aVersions, ",")
	}
	if *forbidden != "" {
		opts.ForbiddenTools = strings.Split(*forbidden, ",")
	}
	opts.SlowPrompt = *slowPrompt
	if *restartCmd != "" {
		opts.Restart = func(ctx context.Context) error {
			out, err := exec.CommandContext(ctx, "sh", "-c", *restartCmd).CombinedOutput()
			if err != nil {
				return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
			}
			return nil
		}
	}
	if *refuseCmd != "" {
		opts.RefusedAtGate, opts.RefusedShell = *refusedAtGate, *refusedShell
		opts.Refuse = func(ctx context.Context, tool, arg string) error {
			cmd := exec.CommandContext(ctx, "sh", "-c", *refuseCmd)
			cmd.Env = append(os.Environ(), "ARC_REFUSED_TOOL="+tool, "ARC_REFUSED_ARG="+arg)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
			}
			return nil
		}
	}
	if *long > 0 {
		opts.LongPrompt = fmt.Sprintf("agent-runtime-contract long turn mockllm-slow-%d", int(long.Seconds()))
		opts.LongWithin = *long + 3*time.Minute
	}
	if *held > 0 {
		opts.HeldPrompt = fmt.Sprintf("agent-runtime-contract held call mockllm-held-%d", int(held.Seconds()))
		opts.HeldWithin = *held + 3*time.Minute
	}
	if *tokenFile != "" {
		token, err := os.ReadFile(*tokenFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "agent-conformance: reading -token-file: %v\n", err)
			os.Exit(2)
		}
		opts.Token = strings.TrimSpace(string(token))
	}
	rep := conformance.Run(ctx, &http.Client{Timeout: 60 * time.Second}, *url, opts)
	fmt.Print(rep.String())
	if !rep.Conformant() {
		os.Exit(1)
	}
}
