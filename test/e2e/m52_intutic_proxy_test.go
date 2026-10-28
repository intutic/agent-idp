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
	"encoding/base64"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M52: Intutic's own proxy governs an agent's model calls (GuardrailPolicy provider
// intutic-proxy). The guardian forwards every call to it, beside it in the sandbox pod, and it to
// the router; an SOP from the policy's ConfigMap denies mock-mcp's reverse tool under the names
// the harnesses offer it (Claude Code mcp__agentidp__reverse, Gemini CLI mcp_agentidp_reverse,
// LangGraph reverse). The echo tool still makes the round trip; a turn whose model calls reverse
// ends with Intutic's refusal
// and the tool never runs; and the guardian records the refusal in the agent's decision log, on
// a stream (Claude Code, Gemini CLI) and in a whole answer (LangGraph). All run on mockllm:
// Claude Code's Messages calls reach it as they came, the guardian naming the model for the proxy
// and its relay restoring the name, and Gemini CLI's Gemini API calls translated to Chat
// Completions. With intutic.toolGates, Intutic's gates in the sandbox hold a review_before:
// call as an ApprovalRequest, and it runs once a person approves it: LangGraph's call to a
// platform tool, and Claude Code's call to its own Bash, through Intutic's hook for it. An External
// agent with a spec.model calls the platform's models through its own endpoint, governed alike.
var _ = Describe("M52: the Intutic proxy and its tool-call gates as a guardrail provider (an SOP refuses or holds a tool call, the guardian records it)", Ordered, func() {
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
    deny_tools: reverse, mcp__agentidp__reverse, mcp_agentidp_reverse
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

	// waitForDecisionLogs waits until usage-ingest keeps agent's decisions (its TelemetryPolicy
	// applied: ConfigMap → kubelet → reload), answering the agent's metering key.
	waitForDecisionLogs := func(agent string) string {
		agentKey := "ma-" + testNamespace + "-" + agent
		ingestProbe := "e2e-m52-ingest-" + agent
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
		return agentKey
	}

	psql := func(query string) string {
		out, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "exec", "deployment/usage-postgres", "--",
			"psql", "-U", "usage", "-d", "usage", "-t", "-A", "-c", query))
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}

	// Claude Code's and Gemini CLI's images are the catalog's nightly tier (not in the fast lane's set).
	for _, tc := range []struct{ agent, harness, model, tool, tag string }{
		{"langgraph", "    type: LangGraph", "mockllm", "reverse", ""},
		{"claudecode", "    type: ClaudeCode", "mockllm", "mcp__agentidp__reverse", " [nightly]"},
		// Gemini CLI calls the Gemini API, which the guardian translates for the proxy.
		{"gemini", "    type: Gemini", "mockllm", "mcp_agentidp_reverse", " [nightly]"},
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
			agentKey := waitForDecisionLogs(tc.agent)

			By("a turn whose model calls the reverse tool ends with Intutic's refusal, the tool never run")
			endpoint := waitForGatewayEndpointM15(testNamespace, tc.agent, m31GatewayEndpoint)
			var out string
			var err error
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

	// An External agent with a spec.model calls the platform's models through its own endpoint on
	// the gateway: its guardian, with the Intutic proxy, in front of the router. The caller brings
	// the agent's key; a call without it is refused, and the SOP governs the model's answer.
	It("an External agent's model calls go through its own endpoint, its guardian and the Intutic proxy", func() {
		const agent = "partner"
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %[2]s, namespace: %[1]s}
spec:
  harness: {type: External, external: {url: "https://partner.example/a2a/"}}
  model: {backend: ExternalAPI, provider: openai, model: mockllm}
  guardrails: {policyRef: %[3]s}
  telemetry: {policyRef: %[4]s}
`, testNamespace, agent, policy, telemetry))

		By("the guardrail facet serves its model endpoint, and status.modelAccess names it")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agent,
				"-o", `jsonpath={.status.conditions[?(@.type=="GuardrailReady")].reason} {.status.modelAccess.baseURL}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("GovernedAtModelEndpoint http://agentidp-gateway.agentidp-system.svc.cluster.local/llm/agents/" + testNamespace + "/" + agent + "/v1"))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		var key string
		Eventually(func(g Gomega) {
			secret, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agent, "-o", "jsonpath={.status.modelAccess.apiKeySecret}"))
			raw, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "secret", strings.TrimSpace(secret), "-o", "jsonpath={.data.api-key}"))
			b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
			g.Expect(err).NotTo(HaveOccurred())
			key = string(b)
			g.Expect(key).NotTo(BeEmpty())
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
		agentKey := waitForDecisionLogs(agent)

		endpoint := "http://agentidp-gateway.agentidp-system.svc.cluster.local/llm/agents/" + testNamespace + "/" + agent + "/v1/chat/completions"
		chat := func(auth, body string) (int, string) {
			args := []string{"-n", testNamespace, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "120", "-o", "/tmp/out", "-w", "%{http_code}",
				"-X", "POST", endpoint, "-H", "Content-Type: application/json", "-d", body}
			if auth != "" {
				args = append(args, "-H", "Authorization: "+auth)
			}
			code, err := utils.Run(exec.Command("kubectl", args...))
			Expect(err).NotTo(HaveOccurred())
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "cat", "/tmp/out"))
			status, _ := strconv.Atoi(strings.TrimSpace(code))
			return status, out
		}
		hello := `{"model":"mockllm","messages":[{"role":"user","content":"hello from the partner"}]}`

		By("a call without the agent's key is refused, never given the guardian's")
		status, out := chat("", hello)
		Expect(status).To(Equal(401), out)

		By("the agent's key reaches the model, through the guardian and the Intutic proxy")
		Eventually(func(g Gomega) {
			status, out := chat("Bearer "+key, hello)
			g.Expect(status).To(Equal(200), out)
			g.Expect(out).To(ContainSubstring("mockllm-echo:"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())

		By("the SOP refuses the model's call to the reverse tool")
		tools := `[{"type":"function","function":{"name":"reverse","description":"reverses text","parameters":{"type":"object","properties":{"text":{"type":"string"}}}}}]`
		status, out = chat("Bearer "+key, fmt.Sprintf(`{"model":"mockllm","tools":%s,"messages":[{"role":"user","content":%q}]}`, tools, probe))
		Expect(status).To(Equal(200), out)
		Expect(out).To(ContainSubstring("[Intutic] Blocked tool call: reverse"), "the answer is Intutic's refusal")
		Eventually(func(g Gomega) {
			rows := psql(fmt.Sprintf(`SELECT source, direction, rule, verdict FROM decision_logs WHERE agent = '%s' AND ts >= '%s';`, agentKey, specStart))
			g.Expect(rows).To(ContainSubstring("guardian|response|intutic.deny_tools.reverse|HIJACK"), rows)
		}, 4*time.Minute, 5*time.Second).Should(Succeed())
	})

	// intutic.toolGates: Intutic's gates in the sandbox hold a review_before: call before it runs:
	// LangGraph's call to the platform's reverse tool, asked of the gates by the harness shim, and
	// Claude Code's call to its own Bash tool, held by the hook Intutic's gates installed for it.
	// The hold is an ApprovalRequest for the tool; once a person approves it, the identical call
	// runs, and the guardian's decision log has the hold and the approved call.
	for _, tc := range []struct{ agent, harness, tool, prompt, ran, tag, what string }{
		{"langgraph-gates", "    type: LangGraph", "reverse", probe, reversedProbe, "",
			"langgraph with tool gates: a review_before: call is held as an ApprovalRequest, and runs once approved"},
		// mockllm's shell probe: the model calls the harness's shell tool to echo a marker.
		{"claudecode-hooks", "    type: ClaudeCode", "Bash", "agent-runtime-contract shell probe mockllm-call-shell", "mockllm-shell-ran", " [nightly]",
			"claudecode with its own hook gate: its Bash call is held as an ApprovalRequest, and runs once approved"},
	} {
		It(tc.what+tc.tag, func() {
			gates, sops := tc.agent+"-policy", tc.agent+"-sops"
			rule := "intutic.sop.local.review_before." + tc.tool
			applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: ConfigMap
metadata: {name: %[4]s, namespace: %[1]s}
data:
  hold.md: |
    ---
    review_before: %[5]s
    ---
    # This call needs a person's yes
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: %[2]s, namespace: %[1]s}
spec:
  provider: intutic-proxy
  intutic: {sopsConfigMapRef: %[4]s, toolGates: true}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalPolicy
metadata: {name: %[6]s-holds, namespace: %[1]s}
spec:
  match: {riskClasses: [%[3]q]}
  minApprovals: 1
  ttlSeconds: 900
`, testNamespace, gates, rule, sops, tc.tool, tc.agent))
			model := fmt.Sprintf("  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m31-key}\n"+
				"  guardrails: {policyRef: %s}\n  telemetry: {policyRef: %s}", gates, telemetry)
			applyManifestM15(m31AgentWithToolOn(testNamespace, tc.agent, tc.harness, "mcp", model))

			By("the guardrail facet is ready, and the sandbox runs the gates beside the harness")
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", tc.agent,
					"-o", `jsonpath={.status.conditions[?(@.type=="GuardrailReady")].status}`))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(Equal("True"))
			}, 3*time.Minute, 5*time.Second).Should(Succeed())
			m31Ask(testNamespace, tc.agent, "mock-mcp-echo", 8*time.Minute)
			agentKey := waitForDecisionLogs(tc.agent)

			send := func() string {
				endpoint := waitForGatewayEndpointM15(testNamespace, tc.agent, m31GatewayEndpoint)
				body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user","messageId":"m52g-%d","parts":[{"kind":"text","text":%q}]}}}`,
					time.Now().UnixNano(), tc.prompt)
				out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "600",
					"-X", "POST", endpoint, "-H", gatewayAuthHeader(), "-H", "Content-Type: application/json", "-d", body))
				Expect(err).NotTo(HaveOccurred())
				return out
			}

			By("the call is held at the gate and does not run")
			out := send()
			Expect(out).NotTo(ContainSubstring(tc.ran), "the held tool ran")
			Expect(out).To(ContainSubstring("HELD"), "the agent's answer carries the gate's hold")

			By("the hold is an ApprovalRequest for the tool; a person approves it")
			var name string
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "approvalrequest",
					"-o", fmt.Sprintf(`jsonpath={range .items[?(@.spec.agentRef=="%s")]}{.metadata.name} {.spec.subject.kind} {.spec.subject.tool}{"\n"}{end}`, tc.agent)))
				g.Expect(err).NotTo(HaveOccurred())
				lines := strings.Split(strings.TrimSpace(out), "\n")
				g.Expect(lines).To(HaveLen(1), out)
				g.Expect(lines[0]).To(HaveSuffix(" ToolCall "+tc.tool), out)
				name = strings.Fields(lines[0])[0]
			}, time.Minute, 2*time.Second).Should(Succeed())
			patch := fmt.Sprintf(`[{"op":"add","path":"/status/decisions","value":[{"by":"kubernetes-admin","verdict":"Approve","decidedAt":"%s"}]}]`,
				time.Now().UTC().Format(time.RFC3339))
			_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "approvalrequest", name,
				"--subresource=status", "--type=json", "--patch", patch))
			Expect(err).NotTo(HaveOccurred())
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "approvalrequest", name, "-o", "jsonpath={.status.phase}"))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(Equal("Approved"))
			}, time.Minute, 2*time.Second).Should(Succeed())

			By("the identical call runs once approved")
			Eventually(func(g Gomega) {
				g.Expect(send()).To(ContainSubstring(tc.ran), "the approved call did not run")
			}, 2*time.Minute, 10*time.Second).Should(Succeed())

			By("the guardian recorded the hold and the approved call, direction tool")
			Eventually(func(g Gomega) {
				rows := psql(fmt.Sprintf(`SELECT source, direction, rule, verdict FROM decision_logs WHERE agent = '%s' AND ts >= '%s';`, agentKey, specStart))
				g.Expect(rows).To(ContainSubstring("guardian|tool|"+rule+"|HOLD_CREATED"), rows)
				g.Expect(rows).To(ContainSubstring("guardian|tool|"+rule+"|HOLD_APPROVED"), rows)
			}, 4*time.Minute, 5*time.Second).Should(Succeed())
		})
	}
})
