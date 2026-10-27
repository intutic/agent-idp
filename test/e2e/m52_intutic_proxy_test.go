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
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M52: Intutic's own proxy governs an agent's model calls (GuardrailPolicy provider
// intutic-proxy). The guardian forwards every call to it, beside it in the sandbox pod, and it to
// the router; an SOP from the policy's ConfigMap denies mock-mcp's reverse tool under the names
// the two harnesses offer it (Claude Code mcp__agentidp__reverse, LangGraph reverse). The echo
// tool still makes the round trip; a turn whose model calls reverse ends with Intutic's refusal
// and the tool never runs; and the guardian records the refusal in the agent's decision log, on
// a stream (Claude Code) and in a whole answer (LangGraph). Claude Code calls Anthropic's
// Messages API, which the proxy serves only for a model whose name says Claude.
var _ = Describe("M52: the Intutic proxy as a guardrail provider (its SOP refuses a tool call, the guardian records it)", Ordered, func() {
	const (
		testNamespace = "e2e-m52"
		operatorNS    = "agentidp-system"
		policy        = "m52-intutic"
		telemetry     = "m52-decisions"
		probe         = "agent-runtime-contract refusal probe mockllm-call-reverse"
	)
	reversedProbe := func() string {
		r := []rune(probe)
		for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
			r[i], r[j] = r[j], r[i]
		}
		return string(r)
	}()
	specStart := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)

	BeforeAll(func() {
		m31Setup(testNamespace)
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: ConfigMap
metadata: {name: m52-sops, namespace: %[1]s}
data:
  no-reverse.md: |
    ---
    deny_tools: reverse, mcp__agentidp__reverse
    ---
    # No reversing

    Text is never reversed for this team.
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: %[2]s, namespace: %[1]s}
spec:
  provider: intutic-proxy
  intutic: {sopsConfigMapRef: m52-sops}
  dlp: {secrets: true, action: redact}
---
apiVersion: platform.agentidp.io/v1beta1
kind: TelemetryPolicy
metadata: {name: %[3]s, namespace: %[1]s}
spec: {decisionLogs: true}
`, testNamespace, policy, telemetry))
	})
	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})
	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			m31DumpOnFailure(testNamespace)
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "logs", "-l", "agents.x-k8s.io/sandbox-name-hash",
				"-c", "intutic-proxy", "--tail=40"))
			_, _ = fmt.Fprintf(GinkgoWriter, "Intutic proxy logs:\n%s\n", out)
		}
	})

	psql := func(query string) string {
		out, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "exec", "deployment/usage-postgres", "--",
			"psql", "-U", "usage", "-d", "usage", "-t", "-A", "-c", query))
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}

	// Claude Code's image is the catalog's nightly tier (built locally, not in the fast lane's set).
	for _, tc := range []struct{ agent, harness, model, tool, tag string }{
		{"langgraph", "    type: LangGraph", "mockllm", "reverse", ""},
		{"claudecode", "    type: ClaudeCode", "claude-mockllm", "mcp__agentidp__reverse", " [nightly]"},
	} {
		It(fmt.Sprintf("%s%s: echo runs, reverse is refused by the SOP and the refusal is in the decision log", tc.agent, tc.tag), func() {
			model := fmt.Sprintf("  model: {backend: ExternalAPI, provider: openai, model: %s, apiKeySecret: m31-key}\n"+
				"  guardrails: {policyRef: %s}\n  telemetry: {policyRef: %s}", tc.model, policy, telemetry)
			applyManifestM15(m31AgentWithToolOn(testNamespace, tc.agent, tc.harness, "mcp", model))

			By("the guardrail facet is ready and the sandbox runs the Intutic proxy beside the guardian")
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", tc.agent,
					"-o", `jsonpath={.status.conditions[?(@.type=="GuardrailReady")].status}`))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(Equal("True"))
			}, 3*time.Minute, 5*time.Second).Should(Succeed())

			By("the echo tool makes the round trip through the guardian, the Intutic proxy and the router")
			m31Ask(testNamespace, tc.agent, "mock-mcp-echo", 8*time.Minute)

			By("usage-ingest keeps this agent's decisions (its TelemetryPolicy applied: ConfigMap → kubelet → reload)")
			agentKey := "ma-" + testNamespace + "-" + tc.agent
			ingestProbe := "e2e-m52-ingest-" + tc.agent
			_, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "run", ingestProbe, "--image=curlimages/curl:8.10.1",
				"--restart=Never", "--command", "--", "sh", "-c", "sleep 600"))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				_, _ = utils.Run(exec.Command("kubectl", "-n", operatorNS, "delete", "pod", ingestProbe, "--ignore-not-found", "--wait=false"))
			})
			_, err = utils.Run(exec.Command("kubectl", "-n", operatorNS, "wait", "--for=condition=Ready", "pod/"+ingestProbe, "--timeout=60s"))
			Expect(err).NotTo(HaveOccurred())
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "exec", ingestProbe, "--", "sh", "-c",
					"curl -sS -m 5 'http://usage-ingest:4318/v1/telemetry-settings?agent="+agentKey+"'"))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(ContainSubstring(`"decisionLogs":true`), out)
			}, 4*time.Minute, 5*time.Second).Should(Succeed())

			By("a turn whose model calls the reverse tool ends with Intutic's refusal, the tool never run")
			endpoint := waitForGatewayEndpointM15(testNamespace, tc.agent, m31GatewayEndpoint)
			var out string
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user","messageId":"m52-%d","parts":[{"kind":"text","text":%q}]}}}`,
				time.Now().UnixNano(), probe)
			out, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "600",
				"-X", "POST", endpoint, "-H", gatewayAuthHeader(), "-H", "Content-Type: application/json", "-d", body))
			Expect(err).NotTo(HaveOccurred())
			Expect(out).NotTo(ContainSubstring(reversedProbe), "the refused tool ran")
			Expect(out).To(ContainSubstring("[Intutic] Blocked tool call: "+tc.tool), "the agent's answer is Intutic's refusal")

			By("the guardian recorded the refusal as its decision, naming Intutic's rule")
			Eventually(func(g Gomega) {
				rows := psql(fmt.Sprintf(`SELECT source, direction, rule, verdict FROM decision_logs WHERE agent = '%s' AND ts >= '%s';`, agentKey, specStart))
				g.Expect(rows).To(ContainSubstring("guardian|response|intutic.deny_tools."+tc.tool+"|HIJACK"), rows)
			}, 4*time.Minute, 5*time.Second).Should(Succeed())
		})
	}
})
