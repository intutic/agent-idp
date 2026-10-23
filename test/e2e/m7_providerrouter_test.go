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

// M7's scenario: a Tenant syncs to a LiteLLM team, and a Declarative ManagedAgent
// referencing that tenant gets its own LiteLLM virtual key instead of a raw provider
// key — kagent's ModelConfig points at LiteLLM (not mockllm directly, unlike M4's suite),
// and a real invocation round-trips kagent -> LiteLLM -> mockllm, with LiteLLM recording
// real spend attributed to the tenant's team. Verified live against a real kind cluster
// (LiteLLM v1.97.0, Aug 2026) while building this adapter — including confirming budget
// enforcement responds HTTP 429 (not 402, an earlier draft assumption) and that
// /team/new is NOT idempotent on team_alias, only on an explicitly client-supplied
// team_id (see pkg/litellm's package doc for the full empirical detail).
//
// Assumes hack/kind/bootstrap.sh already stood up the cluster (LiteLLM + its Postgres,
// kagent, mockllm, our operator with LITELLM_BASE_URL/LITELLM_MASTER_KEY set) — see
// e2e_suite_test.go's BeforeSuite for why this suite skips the shared BeforeSuite's manager
// rebuild/reload.
var _ = Describe("M7: provider router (Tenant -> LiteLLM team, ManagedAgent -> LiteLLM virtual key)", Ordered, func() {
	const (
		testNamespace   = "e2e-m7"
		tenantName      = "e2e-m7-tenant"
		agentName       = "litellm-routed"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)

	BeforeAll(func() {
		By("creating the test namespace")
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())

		onboardNamespaceForKagent(testNamespace, tenantName)
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenantName, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagents", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "ManagedAgent objects:\n%s\n", out)
			tenantOut, _ := utils.Run(exec.Command("kubectl", "get", "tenant", tenantName, "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "Tenant object:\n%s\n", tenantOut)
		}
	})

	It("syncs the Tenant to a LiteLLM team and routes the agent's model traffic through a virtual key", func() {
		By("creating the Tenant")
		tenantManifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata:
  name: %s
spec:
  quotas:
    maxUSDPerDay: "50"
`, tenantName)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(tenantManifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("waiting for LiteLLMTeamReady")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "tenant", tenantName,
				"-o", `jsonpath={.status.conditions[?(@.type=="LiteLLMTeamReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True"))
		}, 30*time.Second, time.Second).Should(Succeed())

		By("applying the ManagedAgent")
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  tenantRef: %s
  harness:
    type: Declarative
    systemMessage: "You are a helpful coding assistant."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
`, agentName, testNamespace, tenantName)
		cmd = exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("waiting for ModelReady and HarnessReady")
		jsonPath := `jsonpath={.status.conditions[?(@.type=="ModelReady")].status}` +
			`{"\n"}{.status.conditions[?(@.type=="HarnessReady")].status}`
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", jsonPath))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True\nTrue"))
		}, 90*time.Second, 2*time.Second).Should(Succeed())

		By("confirming the ModelConfig points at LiteLLM, not mockllm directly")
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kagentKind("modelconfigs"),
			agentName+"-model", "-o", "jsonpath={.spec.openAI.baseUrl}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("litellm."))

		By("confirming the virtual-key Secret was created")
		secretName := fmt.Sprintf("ma-%s-%s", testNamespace, agentName)
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "secret", secretName))
		Expect(err).NotTo(HaveOccurred())

		By("invoking the agent end-to-end: kagent -> LiteLLM (virtual key) -> mockllm")
		// Through the platform gateway: kagent 1.0 serves no HTTP A2A endpoint, and the gateway is
		// how every agent is invoked anyway (M15).
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", `jsonpath={.status.conditions[?(@.type=="GatewayReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True"))
		}, 120*time.Second, 2*time.Second).Should(Succeed())
		endpoint := fmt.Sprintf("%s/a2a/%s/%s/", gatewayEndpoint, testNamespace, agentName)
		script := fmt.Sprintf(`curl -sS -X POST %s `+gatewayAuthShell()+` -H "Content-Type: application/json" `+
			`-d '{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user",`+
			`"parts":[{"kind":"text","text":"e2e-m7-probe"}],"messageId":"e2e-m7-1"}}}'`, endpoint)
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "run", "e2e-m7-curl", "-n", testNamespace,
				"--image=curlimages/curl:latest", "--restart=Never", "--rm", "-i", "--command", "--",
				"sh", "-c", script))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("mockllm-echo: e2e-m7-probe"),
				"the round trip should carry the model's actual reply through LiteLLM, not an error task")
		}, 30*time.Second, 2*time.Second).Should(Succeed())
	})
})
