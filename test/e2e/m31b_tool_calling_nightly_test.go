//go:build e2e
// +build e2e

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

package e2e

import (
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"

	"github.com/intutic/agent-idp/test/utils"
)

// M31b is M31's nightly half: every catalog harness makes the model → tool → model round trip
// through the live gateway, the five frameworks and the five coding agents, alternating MCP (the
// tenant's mock-mcp Service) and UTCP (mock-utcp). Each class says toolCalling: true; this is
// where that is held to account in a cluster, as ARC-10 holds each image to it locally. The
// coding-agent images are M25b's (`HARNESS_IMAGES="claudecode aider openhands sweagent goose codex acp trueforge"
// make harness-images`, then kind load). One agent runs at a time and is deleted after its spec,
// since a coding-agent sandbox is large.
var _ = Describe("M31b: tool calling [nightly] (every catalog harness calls its bound tool when the model asks, through the gateway)", Ordered, func() {
	const testNamespace = "e2e-m31b"

	BeforeAll(func() { m31Setup(testNamespace) })
	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})
	AfterEach(func() { m31DumpOnFailure(testNamespace) })

	for _, tc := range []struct{ harnessType, protocol string }{
		{"LangGraph", "mcp"},
		{"CrewAI", "utcp"},
		{"AutoGen", "utcp"},
		{"GoogleADK", "mcp"},
		{"MSAgentFramework", "utcp"},
		{"ClaudeCode", "mcp"},
		{"Aider", "utcp"},
		{"OpenHands", "mcp"},
		{"SWEAgent", "utcp"},
		{"Goose", "mcp"},
		{"Codex", "utcp"},
		{"QwenCode", "mcp"},
		{"TrueForge", "utcp"},
	} {
		It(fmt.Sprintf("%s answers from its %s tool's result", tc.harnessType, tc.protocol), func() {
			agent := fmt.Sprintf("tools-%s", strings.ToLower(tc.harnessType))
			applyManifestM15(m31AgentWithTool(testNamespace, agent, "    type: "+tc.harnessType, tc.protocol))
			DeferCleanup(func() {
				_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", agent, "--wait=true", "--timeout=180s"))
				_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "toolbinding", agent+"-binding", "--ignore-not-found"))
			})
			// A coding agent's turn is a whole run, and its image is large to start.
			m31Ask(testNamespace, agent, "mock-"+tc.protocol+"-echo", 15*time.Minute)
		})
	}
})
