//go:build e2e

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

// M13b: UTCP tool providers (row 7). A ToolBinding of kind UTCP binds a provider by its
// manual: the operator fetches and validates it and records the tools; a sandboxed harness
// gets the manual URL, the brokered token and TOOL_<NAME>_PROTOCOL=utcp, reads the manual
// itself and advertises the manual's tools on its card; a Declarative agent, whose harness
// speaks MCP only, is refused a UTCP tool at admission.
var _ = Describe("M13b: UTCP tools (ToolBinding kind UTCP fetches the manual; the harness reads it; Declarative agents are refused)", Ordered, func() {
	const (
		testNamespace   = "e2e-m13b"
		agentName       = "utcp-user"
		apiKeySecret    = "sandbox-key"
		toolSecretName  = "utcp-tool-cred"
		bindingName     = "mock-utcp-binding"
		toolName        = "echo-provider"
		guardrailPolicy = "e2e-m13b-guardrails"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		manualURL       = "http://mock-utcp.agentidp-system.svc.cluster.local:8080/utcp"
		toolToken       = "e2e-m13b-mock-utcp-token" // values testDoubles.mockUTCP.token
	)

	BeforeAll(func() {
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "create", "secret", "generic", apiKeySecret, "--from-literal=api-key=sk-dummy-mockllm-not-real"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "create", "secret", "generic", toolSecretName, "--from-literal=api-key="+toolToken))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: %s
  namespace: %s
spec:
  dlp:
    pii: false
    secrets: true
    action: redact
`, guardrailPolicy, testNamespace))
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
  labels: {platform.agentidp.io/e2e-probe: "true"}
spec:
  restartPolicy: Never
  containers:
  - name: curl
    image: curlimages/curl:8.10.1
    command: ["sh", "-c", "sleep 3600"]
`, curlPodNameM15, testNamespace))
			_, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
		}, 15*time.Second, time.Second).Should(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "toolbindings,managedagents", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M13b objects:\n%s\n", out)
		}
	})

	It("binds a UTCP provider by its manual and records the tools it declares", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ToolBinding
metadata:
  name: %s
  namespace: %s
spec:
  agentRef: %s
  toolRef:
    kind: UTCP
    name: %s
  utcp:
    manualURL: %s
  credentialSource: secret
  secretRef: %s
`, bindingName, testNamespace, agentName, toolName, manualURL, toolSecretName))

		By("the binding stays unbound until its agent exists, then fetches the manual")
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: Custom
    image: ghcr.io/intutic/harness-echo:dev
    systemMessage: "e2e-m13b utcp user"
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  sandbox:
    enabled: true
  guardrails:
    policyRef: %s
  tools:
  - name: %s
    kind: UTCP
    toolBindingRef: %s
`, agentName, testNamespace, apiKeySecret, guardrailPolicy, toolName, bindingName))

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "toolbinding", bindingName, "-o",
				`jsonpath={.status.conditions[?(@.type=="Bound")].status}/{.status.conditions[?(@.type=="Bound")].reason}/{.status.conditions[?(@.type=="CredentialReady")].status}/{.status.tools[*]}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True/ManualFetched/True/echo"))
		}, 90*time.Second, 3*time.Second).Should(Succeed())
	})

	It("hands the harness the manual, the token and PROTOCOL=utcp, and the harness advertises the manual's tools", func() {
		endpoint := waitForGatewayEndpointM15(testNamespace, agentName, gatewayEndpoint)

		By("the sandbox pod's harness env carries the three TOOL_ variables")
		var env string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pod", agentName+"-sandbox", "-o",
				`jsonpath={range .spec.containers[?(@.name=="harness")].env[*]}{.name}={.value}{.valueFrom.secretKeyRef.name}{"\n"}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("TOOL_ECHO_PROVIDER_URL=" + manualURL))
			env = out
		}, 60*time.Second, 3*time.Second).Should(Succeed())
		Expect(env).To(ContainSubstring("TOOL_ECHO_PROVIDER_PROTOCOL=utcp"))
		Expect(env).To(ContainSubstring("TOOL_ECHO_PROVIDER_TOKEN=tb-"+bindingName+"-cred"), "the brokered credential, never the user's Secret")

		By("the harness read the manual and lists its tool as a skill on its own card")
		// The card the gateway serves is the platform's AgentCard projection (M22); the
		// harness's own card, read from its pod, is where the manual's tools show up.
		var card string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "sh", "-c",
				fmt.Sprintf(`curl -sS -m 10 http://%s-sandbox.%s.svc.cluster.local:8080/.well-known/agent-card.json`, agentName, testNamespace)))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring(`"id":"tool-echo_provider-echo"`), out)
			card = out
		}, 60*time.Second, 3*time.Second).Should(Succeed())
		Expect(card).To(ContainSubstring("Echoes the given text back"), "the description comes from the manual, not the platform: %s", card)

		By("the platform's own card, served through the gateway, names the manual's tool too")
		expectGatewayAgentCardM15(testNamespace, endpoint, agentName)
		Eventually(func(g Gomega) {
			gatewayCard := curlGatewayM15(testNamespace, endpoint+".well-known/agent-card.json", "")
			g.Expect(gatewayCard).To(ContainSubstring(`UTCP tool \"`+toolName+`\" exposing echo`), gatewayCard)
		}, 90*time.Second, 5*time.Second).Should(Succeed())

		By("and the provider's tool answers the brokered token, exactly as the manual says")
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "sh", "-c",
			fmt.Sprintf(`curl -sS -m 10 -X POST http://mock-utcp.agentidp-system.svc.cluster.local:8080/echo -H 'Authorization: Bearer %s' -H 'Content-Type: application/json' -d '{"text":"via utcp"}'`, toolToken)))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("mock-utcp-echo: via utcp"))
	})

	It("reports an invalid manual on the binding instead of binding it", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ToolBinding
metadata:
  name: bad-manual
  namespace: %s
spec:
  agentRef: %s
  toolRef:
    kind: UTCP
    name: bad-provider
  utcp:
    manualURL: http://mock-utcp.agentidp-system.svc.cluster.local:8080/healthz
  credentialSource: secret
  secretRef: %s
`, testNamespace, agentName, toolSecretName))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "toolbinding", "bad-manual", "-o",
				`jsonpath={.status.conditions[?(@.type=="Bound")].status}/{.status.conditions[?(@.type=="Bound")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("False/ManualInvalid"))
		}, 60*time.Second, 3*time.Second).Should(Succeed())
	})

	It("refuses a UTCP tool on a Declarative agent at admission", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: declarative-utcp
  namespace: %s
spec:
  harness:
    type: Declarative
    systemMessage: "no manuals here"
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  tools:
  - name: %s
    kind: UTCP
    toolBindingRef: %s
`, testNamespace, apiKeySecret, toolName, bindingName))
		out, err := utils.Run(cmd)
		Expect(err).To(HaveOccurred())
		Expect(out + err.Error()).To(ContainSubstring("speaks MCP only"))
	})
})
