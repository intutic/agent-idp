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

// This suite is the M4 "first demoable slice" scenario: a ManagedAgent, driven entirely by
// our operator, fans out to a real kagent Agent + ModelConfig, both go Ready, and a live
// chat request round-trips through kagent's A2A gateway to mockllm and back.
//
// Unlike the "Manager" suite in e2e_test.go, this suite does NOT deploy the operator itself
// — it assumes hack/kind/bootstrap.sh has already stood up the full dev cluster (Cilium,
// cert-manager, kagent, mockllm, our operator with TEST_MODEL_BASE_URL_OVERRIDE pointed at
// mockllm). Run `make e2e-fast` after `hack/kind/bootstrap.sh`, not as part of the
// from-scratch `make test-e2e` lane, which only smoke-tests the bare operator deployment.
var _ = Describe("M4: kagent adapter (ManagedAgent -> kagent Agent/ModelConfig -> mockllm)", Ordered, func() {
	const (
		testNamespace = "e2e-m4"
		agentName     = "coding-helper"
		apiKeySecret  = "anthropic-key"
		// gatewayEndpoint matches pkg/gateway.Endpoint's shape for the chart's default
		// gatewayName ("agentidp-gateway") in the operator's own release namespace
		// ("agentidp-system", matching hack/kind/bootstrap.sh) — M15/D14 made this true
		// for every ManagedAgent regardless of harness type (GatewayReconciler runs after
		// facetHarness and unconditionally overwrites ma.Status.Endpoint), so a
		// Declarative/kagent-routed agent's endpoint is no longer kagent-controller's own
		// direct A2A address (that URL is still what the gateway's AgentgatewayBackend
		// resolves to internally — see pkg/gateway's doc — just no longer what callers see).
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)

	BeforeAll(func() {
		if !kagentIsV1alpha2() {
			Skip("kagent 0.10.x (v1alpha2) is not served here; kagent 1.0 is covered by M4b")
		}
		By("creating the test namespace")
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())

		By("creating a dummy provider API key secret (mockllm never validates it)")
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", apiKeySecret,
			"-n", testNamespace, "--from-literal=api-key=sk-dummy-mockllm-not-real"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"managedagents,agents.kagent.dev,modelconfigs.kagent.dev", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "ManagedAgent/kagent objects:\n%s\n", out)
		}
	})

	It("creates a ManagedAgent that reaches ModelReady and HarnessReady via kagent", func() {
		By("applying the ManagedAgent")
		// NOTE: model name must not collide with a recognized vendor pattern (kagent's
		// routing pattern-matches on the name, not only spec.model.provider) — see
		// pkg/kagent/modelconfig_builder.go's GOTCHA note.
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: Declarative
    systemMessage: "You are a helpful coding assistant."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
`, agentName, testNamespace, apiKeySecret)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("waiting for the kagent Agent and ModelConfig to be created")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"agents.kagent.dev,modelconfigs.kagent.dev", "--no-headers"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring(agentName))
			g.Expect(out).To(ContainSubstring(agentName + "-model"))
		}, 30*time.Second, time.Second).Should(Succeed())

		By("waiting for ModelReady and HarnessReady on the ManagedAgent")
		// Ready itself legitimately stays False/Provisioning until M5/M6 land guardrail+network
		// (secure-by-default aggregation) — this suite only asserts the two facets M4 owns.
		jsonPath := `jsonpath={.status.conditions[?(@.type=="ModelReady")].status}` +
			`{"\n"}{.status.conditions[?(@.type=="HarnessReady")].status}`
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", jsonPath))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True\nTrue"))
		}, 90*time.Second, 2*time.Second).Should(Succeed())

		By("reading back the resolved A2A endpoint")
		endpoint, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
			"-o", "jsonpath={.status.endpoint}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(endpoint).To(Equal(fmt.Sprintf("%s/a2a/%s/%s/", gatewayEndpoint, testNamespace, agentName)))

		By("invoking the agent end-to-end and confirming the reply came from mockllm")
		script := fmt.Sprintf(`curl -sS -X POST %s `+gatewayAuthShell()+` -H "Content-Type: application/json" `+
			`-d '{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user",`+
			`"parts":[{"kind":"text","text":"e2e-m4-probe"}],"messageId":"e2e-m4-1"}}}'`, endpoint)
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "run", "e2e-m4-curl", "-n", testNamespace,
				"--image=curlimages/curl:latest", "--restart=Never", "--rm", "-i", "--command", "--",
				"sh", "-c", script))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("mockllm-echo: e2e-m4-probe"),
				"the A2A round trip should carry the model's actual reply, not an error task")
		}, 30*time.Second, 2*time.Second).Should(Succeed())
	})
})
