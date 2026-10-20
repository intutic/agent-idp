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
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M31: harnesses call their tools. A sandboxed agent bound to a tool — an MCP server running as a
// Service in the tenant's own namespace, or a UTCP manual — asks its model through the gateway, the
// guardian and LiteLLM; mockllm, offered the tool, calls it; the harness runs the call against the
// real test double (presenting the brokered token as a bearer, through the sandbox's
// NetworkPolicy, which admits the tool's namespace and port) and hands the model the result; the
// reply the caller gets back is the model's answer from it. harness-chat (the shim's own loop),
// LangGraph (a ToolNode) and AutoGen (an AssistantAgent with tools) each make the round trip, over
// MCP or UTCP. The session header on model calls is checked locally (ARC-11), since LiteLLM does
// not pass it on to mockllm.
// The M31 world: a mock-mcp in the tenant's own namespace (a Service-kind tool) and the chart's
// mock-utcp, each requiring its bearer, and a curl pod to call the gateway from.
const (
	m31GatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	m31MCPService      = "tools-mcp"
	m31MCPURL          = "http://" + m31MCPService + ":8080/mcp"
	// m31MCPModernService is a second mock-mcp that speaks only MCP 2026-07-28 (stateless; Q3 of
	// the AOS section 05 plan): a harness bound to it must speak the current revision.
	m31MCPModernService = "tools-mcp-modern"
	m31MCPModernURL     = "http://" + m31MCPModernService + ":8080/mcp"
	m31UTCPManualURL    = "http://mock-utcp.agentidp-system.svc.cluster.local:8080/utcp"
	m31MCPToken         = "mock-mcp-dev-token"       // values testDoubles.mockMCP.token
	m31UTCPToken        = "e2e-m13b-mock-utcp-token" // values testDoubles.mockUTCP.token
)

// m31Setup creates namespace with the model key, the tool tokens, a guardrail policy, the
// tenant's mock-mcp and the curl pod.
func m31Setup(namespace string) {
	_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+namespace, "--timeout=240s"))
	_, err := utils.Run(exec.Command("kubectl", "create", "ns", namespace))
	Expect(err).NotTo(HaveOccurred())
	applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m31-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: v1
kind: Secret
metadata: {name: m31-mcp-token, namespace: %[1]s}
stringData: {api-key: %[2]s}
---
apiVersion: v1
kind: Secret
metadata: {name: m31-utcp-token, namespace: %[1]s}
stringData: {api-key: %[3]s}
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: default-guardrails, namespace: %[1]s}
spec: {dlp: {pii: false, secrets: true, action: redact}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: %[5]s, namespace: %[1]s}
spec:
  selector: {matchLabels: {app: %[5]s}}
  template:
    metadata: {labels: {app: %[5]s}}
    spec:
      containers:
      - name: mock-mcp
        image: %[6]s
        env: [{name: MOCK_MCP_TOKEN, value: %[2]s}]
        ports: [{containerPort: 8080}]
---
apiVersion: v1
kind: Service
metadata: {name: %[5]s, namespace: %[1]s}
spec:
  selector: {app: %[5]s}
  ports: [{port: 8080, targetPort: 8080}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: %[7]s, namespace: %[1]s}
spec:
  selector: {matchLabels: {app: %[7]s}}
  template:
    metadata: {labels: {app: %[7]s}}
    spec:
      containers:
      - name: mock-mcp
        image: %[6]s
        env: [{name: MOCK_MCP_TOKEN, value: %[2]s}, {name: MOCK_MCP_STATELESS_ONLY, value: "1"}]
        ports: [{containerPort: 8080}]
---
apiVersion: v1
kind: Service
metadata: {name: %[7]s, namespace: %[1]s}
spec:
  selector: {app: %[7]s}
  ports: [{port: 8080, targetPort: 8080}]
---
apiVersion: v1
kind: Pod
metadata: {name: %[4]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]}
`, namespace, m31MCPToken, m31UTCPToken, curlPodNameM15, m31MCPService, e2eImage("mock-mcp"), m31MCPModernService))
	_, err = utils.Run(exec.Command("kubectl", "-n", namespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
	Expect(err).NotTo(HaveOccurred())
	for _, d := range []string{m31MCPService, m31MCPModernService} {
		_, err = utils.Run(exec.Command("kubectl", "-n", namespace, "rollout", "status", "deployment/"+d, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	}
}

// m31AgentWithTool renders a sandboxed agent of harness (a type, and an image for Custom) bound
// to one tool over protocol, with its ToolBinding.
func m31AgentWithTool(namespace, name, harnessBlock, protocol string) string {
	kind, toolRefBlock := "Service", "    kind: Service\n    name: "+m31MCPService
	toolURL := "    url: " + m31MCPURL + "\n"
	bindingExtra, secret := "", "m31-mcp-token"
	switch protocol {
	case "utcp":
		kind, toolRefBlock, toolURL = "UTCP", fmt.Sprintf("    kind: UTCP\n    name: %s-tool", name), ""
		bindingExtra, secret = "  utcp:\n    manualURL: "+m31UTCPManualURL+"\n", "m31-utcp-token"
	case "mcp-stateless":
		toolRefBlock, toolURL = "    kind: Service\n    name: "+m31MCPModernService, "    url: "+m31MCPModernURL+"\n"
	}
	return fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ToolBinding
metadata: {name: %[1]s-binding, namespace: %[2]s}
spec:
  agentRef: %[1]s
  toolRef:
%[3]s
%[4]s  credentialSource: secret
  secretRef: %[5]s
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  harness:
%[6]s
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m31-key}
  sandbox: {enabled: true}
  tools:
  - name: %[1]s-tool
    kind: %[7]s
%[8]s    toolBindingRef: %[1]s-binding
`, name, namespace, toolRefBlock, bindingExtra, secret, harnessBlock, kind, toolURL)
}

// m31Ask sends one message through the gateway until the reply is the model's answer from the
// tool's result, within within. It retries because the binding becomes Bound after the agent's
// first sandbox starts, and only a bound tool reaches the harness: the sandbox then rolls onto
// the template that carries it.
func m31Ask(namespace, agent, toolEcho string, within time.Duration) string {
	Eventually(func(g Gomega) {
		out, err := utils.Run(exec.Command("kubectl", "-n", namespace, "get", "toolbinding", agent+"-binding",
			"-o", `jsonpath={.status.conditions[?(@.type=="Bound")].status}/{.status.conditions[?(@.type=="CredentialReady")].status}`))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out).To(Equal("True/True"))
	}, 2*time.Minute, 3*time.Second).Should(Succeed())
	endpoint := waitForGatewayEndpointM15(namespace, agent, m31GatewayEndpoint)
	var reply string
	Eventually(func(g Gomega) {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user","messageId":"m-%d","parts":[{"kind":"text","text":"what does the tool say"}]}}}`,
			time.Now().UnixNano())
		out, err := utils.Run(exec.Command("kubectl", "-n", namespace, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "600",
			"-X", "POST", endpoint, "-H", gatewayAuthHeader(), "-H", "Content-Type: application/json", "-d", body))
		g.Expect(err).NotTo(HaveOccurred())
		// The tool's echo after mockllm's: coding agents frame a tool result ("OBSERVATION:") and
		// hand the tool their own task text, so only the order is fixed (conformance's ARC-10 too).
		g.Expect(out).To(MatchRegexp(`mockllm-echo: .*`+regexp.QuoteMeta(toolEcho+": ")),
			"model → tool → model: the reply is the model's answer from the tool's result")
		reply = out
	}, within, 10*time.Second).Should(Succeed())
	return reply
}

// m31DumpOnFailure logs the namespace's agents, bindings, pods and harness logs after a failed spec.
func m31DumpOnFailure(namespace string) {
	if CurrentSpecReport().Failed() {
		out, _ := utils.Run(exec.Command("kubectl", "-n", namespace, "get", "managedagents,toolbindings,pods", "-o", "wide"))
		logs, _ := utils.Run(exec.Command("kubectl", "-n", namespace, "logs", "-l", "agents.x-k8s.io/sandbox-name-hash", "--tail=30", "--all-containers"))
		_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nharness logs:\n%s\n", out, logs)
	}
}

// M31: harnesses call their tools. A sandboxed agent bound to a tool — an MCP server running as a
// Service in the tenant's own namespace, or a UTCP manual — asks its model through the gateway, the
// guardian and LiteLLM; mockllm, offered the tool, calls it; the harness runs the call against the
// real test double (presenting the brokered token as a bearer, through the sandbox's
// NetworkPolicy, which admits the tool's namespace and port) and hands the model the result; the
// reply the caller gets back is the model's answer from it. harness-chat (the shim's own loop),
// LangGraph (a ToolNode) and AutoGen (an AssistantAgent with tools) each make the round trip, over
// MCP or UTCP; M31b takes every catalog harness through it nightly. The session header on model
// calls is checked locally (ARC-11), since LiteLLM does not pass it on to mockllm.
var _ = Describe("M31: tool calling (sandboxed harnesses call their bound MCP and UTCP tools when the model asks, through the gateway)", Ordered, func() {
	const testNamespace = "e2e-m31"

	BeforeAll(func() { m31Setup(testNamespace) })
	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})
	AfterEach(func() { m31DumpOnFailure(testNamespace) })

	for _, tc := range []struct {
		agent, harness, protocol string
	}{
		{"chat-mcp", "    type: Custom\n    image: " + e2eImage("harness-chat"), "mcp"},
		{"langgraph-utcp", "    type: LangGraph", "utcp"},
		{"autogen-mcp", "    type: AutoGen", "mcp"},
		// MCP 2026-07-28 only: the Go SDK's client and the Python shim's speak it first.
		{"echo-mcp-stateless", "    type: Custom\n    image: " + e2eImage("harness-echo"), "mcp-stateless"},
		{"chat-mcp-stateless", "    type: Custom\n    image: " + e2eImage("harness-chat"), "mcp-stateless"},
	} {
		It(fmt.Sprintf("%s answers from its %s tool's result", tc.agent, tc.protocol), func() {
			applyManifestM15(m31AgentWithTool(testNamespace, tc.agent, tc.harness, tc.protocol))
			m31Ask(testNamespace, tc.agent, "mock-"+strings.TrimSuffix(tc.protocol, "-stateless")+"-echo", 6*time.Minute)
		})
	}
})
