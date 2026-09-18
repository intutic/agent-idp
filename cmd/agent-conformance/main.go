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
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/ishangupta-ds/agent-idp/pkg/harness/conformance"
)

func main() {
	url := flag.String("url", "", "agent base URL (ending in /), e.g. its gateway endpoint")
	expectedURL := flag.String("expect-card-url", "", "URL the agent card must advertise (default: --url)")
	timeout := flag.Duration("timeout", 2*time.Minute, "overall timeout")
	flag.Parse()
	if *url == "" {
		fmt.Fprintln(os.Stderr, "--url is required")
		os.Exit(2)
	}
	if *expectedURL == "" {
		*expectedURL = *url
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	rep := conformance.Run(ctx, &http.Client{Timeout: 60 * time.Second}, *url, conformance.Options{ExpectedURL: *expectedURL})
	fmt.Print(rep.String())
	if !rep.Conformant() {
		os.Exit(1)
	}
}
