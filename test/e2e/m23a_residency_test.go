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

// M23 commit 1: single-cluster data residency for model providers, before any fleet work. An
// EU-resident tenant's agent is denied a US-hosted provider at admission; the jurisdiction
// table is data (a ConfigMap), so reclassifying the provider admits it; and taking that
// reclassification back revokes the agent's LiteLLM key at runtime, which a real invocation
// through the gateway observes as a LiteLLM authentication error; restoring it re-mints the key.
var _ = Describe("M23a: provider residency (EU tenant denied a US provider at admission; jurisdiction table is live data; runtime re-check revokes and restores model access)", Ordered, func() {
	const (
		testNamespace   = "e2e-m23a"
		tenantName      = "e2e-m23a-eu"
		agentName       = "eu-agent"
		curlPod         = "e2e-m23a-curl"
		operatorNS      = "agentidp-system"
		jurisdictionsCM = "agentidp-provider-jurisdictions"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)

	agentManifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  tenantRef: %s
  harness:
    type: Declarative
    systemMessage: "You answer briefly."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
`, agentName, testNamespace, tenantName)

	apply := func(manifest string) error {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		out, err := utils.Run(cmd)
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	}
	reclassifyOpenAIAsEU := func() {
		Expect(apply(fmt.Sprintf(`
apiVersion: v1
kind: ConfigMap
metadata:
  name: %s
  namespace: %s
data:
  openai: EU
`, jurisdictionsCM, operatorNS))).To(Succeed())
	}
	modelReady := func() string {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
			"-o", `jsonpath={.status.conditions[?(@.type=="ModelReady")].status}/{.status.conditions[?(@.type=="ModelReady")].reason}`))
		Expect(err).NotTo(HaveOccurred())
		return out
	}
	invoke := func(text string) string {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":%q}],"messageId":"%s"}}}`,
			text, text)
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--",
			"curl", "-sS", "-m", "60", "-X", "POST", fmt.Sprintf("%s/a2a/%s/%s/", gatewayEndpoint, testNamespace, agentName),
			"-H", gatewayAuthHeader(), "-H", "Content-Type: application/json", "-d", body))
		return out
	}

	BeforeAll(func() {
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		Expect(apply(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata:
  name: %s
spec:
  residency: eu
`, tenantName))).To(Succeed())
		onboardNamespaceForKagent(testNamespace, tenantName)
		Eventually(func() error {
			return apply(fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
spec:
  restartPolicy: Never
  containers:
  - name: curl
    image: curlimages/curl:8.11.1
    command: ["sleep", "3600"]
`, curlPod, testNamespace))
		}, 15*time.Second, time.Second).Should(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", operatorNS, "delete", "configmap", jurisdictionsCM, "--ignore-not-found"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenantName, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagents", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M23a agents:\n%s\n", out)
			out, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions", "-o",
				`jsonpath={range .items[*]}{.metadata.name} {.metadata.creationTimestamp} instance={.status.kagentInstanceID} key={.status.liteLLMKeySecretRef} harness={.status.conditions[?(@.type=="HarnessReady")].reason}{"\n"}{end}`))
			_, _ = fmt.Fprintf(GinkgoWriter, "M23a sessions:\n%s\n", out)
		}
	})

	It("denies the EU tenant's agent a US-hosted provider at admission", func() {
		err := apply(agentManifest)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`provider "openai" is hosted in US, which violates data residency "EU"`))
	})

	It("admits the agent once the jurisdiction table reclassifies the provider, and it serves real traffic", func() {
		reclassifyOpenAIAsEU()
		Expect(apply(agentManifest)).To(Succeed())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={.status.conditions[?(@.type=="ModelReady")].status}{.status.conditions[?(@.type=="HarnessReady")].status}{.status.conditions[?(@.type=="GatewayReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("TrueTrueTrue"))
		}, 150*time.Second, 3*time.Second).Should(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(invoke("m23a-before")).To(ContainSubstring("mockllm-echo: m23a-before"))
		}, 90*time.Second, 5*time.Second).Should(Succeed())
	})

	It("revokes model access at runtime when the reclassification is withdrawn", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "delete", "configmap", jurisdictionsCM))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			g.Expect(modelReady()).To(Equal("False/ProviderPolicyDenied"))
		}, 90*time.Second, 3*time.Second).Should(Succeed())

		// On the kagent 0.10.x path the agent's own key carries the call, and LiteLLM rejects it once
		// revoked. On kagent 1.0 each session calls with its own key: the session keys are revoked
		// too, and the session router holds the call and names the denial (found live: revoking
		// only the agent's key left every session reaching the withdrawn provider).
		By("a real invocation no longer reaches the model")
		Eventually(func(g Gomega) {
			reply := invoke("m23a-after")
			g.Expect(reply).NotTo(ContainSubstring("mockllm-echo"))
			if kagentIsV1alpha2() {
				g.Expect(reply).To(ContainSubstring("Invalid proxy server token"))
			} else {
				g.Expect(reply).To(ContainSubstring("ProviderPolicyDenied"))
			}
		}, 90*time.Second, 5*time.Second).Should(Succeed())
	})

	It("restores model access when the provider is allowed again, re-minting the revoked key", func() {
		reclassifyOpenAIAsEU()
		Eventually(func(g Gomega) {
			g.Expect(modelReady()).To(HavePrefix("True/"))
		}, 90*time.Second, 3*time.Second).Should(Succeed())

		// kagent re-reads the rewritten virtual-key Secret on its own resync (~30–45s live),
		// so the first calls after ModelReady can still carry the revoked key.
		Eventually(func(g Gomega) {
			g.Expect(invoke("m23a-restored")).To(ContainSubstring("mockllm-echo: m23a-restored"))
		}, 150*time.Second, 10*time.Second).Should(Succeed())
	})
})
