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

// This is the M13 "MCP tools go live" scenario: a ToolBinding brokers a credential onto an
// EXISTING kagent RemoteMCPServer object (pointed at the shared mock-mcp test double), a
// ManagedAgent references it via spec.tools[], and the whole chain is proven with REAL
// protocol traffic — kagent's own RemoteMCPServer controller performs the actual MCP
// initialize/tools/list handshake against mock-mcp, not a stand-in for it. That handshake
// succeeding (status.conditions[Accepted]=True, status.discoveredTools containing "echo")
// is the genuine "MCP round trip": proof a real MCP client (kagent) can talk to our tool
// server end-to-end. This suite does NOT attempt to make mockllm itself decide to invoke
// the tool — mockllm is a deterministic echo server with no tool-calling capability, so
// that would test nothing real; the ToolBinding/RemoteMCPServer/kagent-tools[] wiring this
// milestone actually built is what gets exercised here.
//
// Assumes hack/kind/bootstrap.sh has already stood up the full dev cluster (mock-mcp
// included, gated by testDoubles.enabled — see charts/agent-idp/templates/testdoubles/
// mock-mcp.yaml). Run via `make e2e-fast`/`make e2e-full`, not the from-scratch lane.
var _ = Describe("M13: tool wiring (ToolBinding -> kagent RemoteMCPServer -> Agent.spec.tools -> real MCP handshake)", Ordered, func() {
	const (
		testNamespace  = "e2e-m13"
		agentName      = "tool-user"
		apiKeySecret   = "anthropic-key"
		toolSecretName = "mcp-tool-cred"
		toolServerName = "mock-mcp-tool"
		bindingName    = "mock-mcp-binding"
		mockMCPURL     = "http://mock-mcp.agentidp-system.svc.cluster.local:8080/mcp"
	)

	BeforeAll(func() {
		By("creating the test namespace")
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")

		By("creating a dummy provider API key secret (mockllm never validates it)")
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", apiKeySecret,
			"-n", testNamespace, "--from-literal=api-key=sk-dummy-mockllm-not-real"))
		Expect(err).NotTo(HaveOccurred())

		By("creating the tool credential secret ToolBindingReconciler will broker")
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", toolSecretName,
			"-n", testNamespace, "--from-literal=api-key=mock-mcp-dev-token"))
		Expect(err).NotTo(HaveOccurred())

		By("creating the RemoteMCPServer object pointed at the shared mock-mcp test double")
		// ToolBindingReconciler never creates this object itself (see
		// internal/controller/toolbinding_controller.go's type doc: ToolBindingSpec
		// carries no url/description to build one from) — same posture as an admin or a
		// future MCP-catalog controller provisioning it out of band.
		rmcp := fmt.Sprintf(`
apiVersion: %s
kind: RemoteMCPServer
metadata:
  name: %s
  namespace: %s
spec:
  description: "M13 e2e mock MCP tool"
  url: %s
`, kagentGroupVersion(), toolServerName, testNamespace, mockMCPURL)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(rmcp)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"managedagents,toolbindings,"+kagentKind("remotemcpservers")+","+kagentKind("agents"), "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M13 objects:\n%s\n", out)
		}
	})

	It("brokers credentials, wires the tool into kagent, and completes a real MCP handshake", func() {
		By("applying the ToolBinding (its agentRef doesn't need to resolve yet — only ManagedAgent's toolBindingRef is admission-checked, not the reverse)")
		tb := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ToolBinding
metadata:
  name: %s
  namespace: %s
spec:
  agentRef: %s
  toolRef:
    kind: RemoteMCPServer
    name: %s
  credentialSource: secret
  secretRef: %s
`, bindingName, testNamespace, agentName, toolServerName, toolSecretName)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(tb)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("applying the ManagedAgent referencing the tool via toolBindingRef")
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: Declarative
    systemMessage: "You are a helpful assistant with tool access."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  tools:
  - name: %s
    kind: RemoteMCPServer
    toolBindingRef: %s
`, agentName, testNamespace, apiKeySecret, toolServerName, bindingName)
		cmd = exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("waiting for the ToolBinding to report Bound and CredentialReady (now that the agent it references exists)")
		// ToolBindingReconciler has no watch on ManagedAgent (this repo's controllers use
		// periodic resync, never .Owns()/.Watches() on unrelated kinds) — its first
		// reconcile (right after creation, before the agent existed) already reported
		// AgentNotFound, so this only resolves on the NEXT periodic resync
		// (toolBindingRequeueInterval = 30s from that first reconcile). Timeout comfortably
		// exceeds 30s so this doesn't race the exact boundary.
		jsonPath := `jsonpath={.status.conditions[?(@.type=="Bound")].status}` +
			`{"\n"}{.status.conditions[?(@.type=="CredentialReady")].status}`
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "toolbinding", bindingName,
				"-o", jsonPath))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True\nTrue"))
		}, 45*time.Second, 2*time.Second).Should(Succeed())

		By("confirming the RemoteMCPServer's headersFrom reads the derived Bearer header Secret")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kagentKind("remotemcpservers"),
				toolServerName, "-o", "jsonpath={.spec.headersFrom[0].valueFrom.name}/{.spec.headersFrom[0].valueFrom.key}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("tb-" + bindingName + "-cred-header/authorization"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("kagent completes the MCP handshake with mock-mcp, which admits only Authorization: Bearer <its token>")
		// mock-mcp requires the chart's token (testDoubles.mockMCP.token) as a bearer, so the
		// tools kagent discovers prove the credential reached the tool in the contract's form.
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kagentKind("remotemcpservers"),
				toolServerName, "-o", "jsonpath={.status.discoveredTools[*].name}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("echo"), "kagent should have discovered mock-mcp's one real tool")
		}, 90*time.Second, 3*time.Second).Should(Succeed())

		By("waiting for ModelReady and HarnessReady on the ManagedAgent")
		jsonPath = `jsonpath={.status.conditions[?(@.type=="ModelReady")].status}` +
			`{"\n"}{.status.conditions[?(@.type=="HarnessReady")].status}`
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", jsonPath))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True\nTrue"))
		}, 90*time.Second, 2*time.Second).Should(Succeed())

		By("confirming the kagent object actually carries our RemoteMCPServer in its tools")
		kind, jsonPath := "agenttemplates.api.kagent.dev", "jsonpath={.spec.tools[0].mcp.server.name}"
		if kagentIsV1alpha2() {
			kind, jsonPath = "agents.kagent.dev", "jsonpath={.spec.declarative.tools[0].mcpServer.name}"
		}
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kind, agentName, "-o", jsonPath))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal(toolServerName))
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("rotating the credential secret and confirming the projected copy re-syncs")
		rotateCmd := exec.Command("kubectl", "-n", testNamespace, "create", "secret", "generic", toolSecretName,
			"--from-literal=api-key=e2e-m13-rotated-token", "--dry-run=client", "-o", "yaml")
		rotated, err := utils.Run(rotateCmd)
		Expect(err).NotTo(HaveOccurred())
		applyCmd := exec.Command("kubectl", "apply", "-f", "-")
		applyCmd.Stdin = strings.NewReader(rotated)
		_, err = utils.Run(applyCmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "secret",
				"tb-"+bindingName+"-cred", "-o", "jsonpath={.data.api-key}"))
			g.Expect(err).NotTo(HaveOccurred())
			// base64 of "e2e-m13-rotated-token"
			g.Expect(out).To(Equal("ZTJlLW0xMy1yb3RhdGVkLXRva2Vu"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "secret",
				"tb-"+bindingName+"-cred-header", "-o", "jsonpath={.data.authorization}"))
			g.Expect(err).NotTo(HaveOccurred())
			// base64 of "Bearer e2e-m13-rotated-token": the header follows the rotation too
			g.Expect(out).To(Equal("QmVhcmVyIGUyZS1tMTMtcm90YXRlZC10b2tlbg=="))
		}, 60*time.Second, 2*time.Second).Should(Succeed())
	})

	It("denies a ManagedAgent with a dangling toolBindingRef", func() {
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: dangling-toolbinding-agent
  namespace: %s
spec:
  harness:
    type: Declarative
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  tools:
  - name: ghost-tool
    kind: RemoteMCPServer
    toolBindingRef: does-not-exist
`, testNamespace, apiKeySecret)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		out, err := utils.Run(cmd)
		Expect(err).To(HaveOccurred(), "expected admission to deny a dangling toolBindingRef, got: %s", out)
	})
})
