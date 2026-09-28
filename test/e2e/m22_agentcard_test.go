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
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/intutic/agent-idp/test/utils"
)

// M22's milestone-closing scenario: one kagent-routed agent's AgentCard, created and owned by
// the operator, converges as a policy, a tool, and memory are attached; its cost matches rows
// written straight into usage_events to the micro-dollar; and the gateway's discovery document
// for the agent is that card. AgentWorkflow dependency edges are covered in envtest only —
// creating a workflow here would launch real a2acaller steps against agents this gate doesn't
// run.
var _ = Describe("M22: agent card (card converges after tool/memory/policy mutations; gateway discovery doc serves the aggregated card; cost fields match metering sums exactly)", Ordered, func() {
	const (
		testNamespace   = "e2e-m22"
		agentName       = "planner"
		apiKeySecret    = "planner-key"
		curlPod         = "e2e-m22-curl"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		mockMCPURL      = "http://mock-mcp.agentidp-system.svc.cluster.local:8080/mcp"
		operatorNS      = "agentidp-system"
		// Projection polls every 60s; allow two refreshes plus reconcile latency.
		cardTimeout = 150 * time.Second
	)
	agentAlias := fmt.Sprintf("ma-%s-%s", testNamespace, agentName)

	cardField := func(jsonPath string) string {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentcard", agentName, "-o", "jsonpath="+jsonPath))
		Expect(err).NotTo(HaveOccurred())
		return out
	}

	BeforeAll(func() {
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", apiKeySecret,
			"-n", testNamespace, "--from-literal=api-key=sk-dummy-mockllm-not-real"))
		Expect(err).NotTo(HaveOccurred())

		podManifest := fmt.Sprintf(`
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
`, curlPod, testNamespace)
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(podManifest)
			_, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
		}, 15*time.Second, time.Second).Should(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", operatorNS, "exec", "deployment/usage-postgres", "--",
			"psql", "-U", "usage", "-d", "usage", "-c", fmt.Sprintf(`DELETE FROM usage_events WHERE agent = '%s';`, agentAlias)))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentcards,managedagents,toolbindings,memorybindings", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M22 objects:\n%s\n", out)
		}
	})

	It("creates an owned card for a new agent and projects its baseline", func() {
		applyManifestM22(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  purpose: "Plans release work for the platform team"
  harness:
    type: Declarative
    systemMessage: "You plan releases."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  guardrails:
    dlp: none
`, agentName, testNamespace, apiKeySecret))

		By("waiting for the card to project with the agent's gateway endpoint")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentcard", agentName, "-o",
				`jsonpath={.status.conditions[?(@.type=="Projected")].status}|{.status.endpoint}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal(fmt.Sprintf("True|%s/a2a/%s/%s/", gatewayEndpoint, testNamespace, agentName)))
		}, cardTimeout, 3*time.Second).Should(Succeed())

		Expect(cardField(`{.metadata.ownerReferences[0].kind}/{.metadata.ownerReferences[0].name}`)).To(Equal("ManagedAgent/" + agentName))
		Expect(cardField(`{.status.purpose}`)).To(Equal("Plans release work for the platform team"))
		Expect(cardField(`{.status.permissionsSummary.modelProviders[0]}`)).To(Equal("openai"))
		By("baseline risk: not sandboxed +20, no guardrail policy +15, DLP off +15, prompt injection off +10")
		Expect(cardField(`{.status.riskScore}`)).To(Equal("60"))
	})

	It("converges after a policy, a tool, and a memory binding are attached", func() {
		applyManifestM22(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: release-guardrails
  namespace: %[1]s
spec:
  dlp:
    secrets: true
    action: redact
---
apiVersion: v1
kind: Secret
metadata:
  name: tracker-token
  namespace: %[1]s
stringData:
  api-key: mock-mcp-dev-token
---
apiVersion: kagent.dev/%[4]s
kind: RemoteMCPServer
metadata:
  name: tracker
  namespace: %[1]s
spec:
  description: "M22 e2e mock MCP tool"
  url: %[3]s
---
apiVersion: platform.agentidp.io/v1beta1
kind: ToolBinding
metadata:
  name: tracker-binding
  namespace: %[1]s
spec:
  agentRef: %[2]s
  toolRef: {kind: RemoteMCPServer, name: tracker}
  credentialSource: secret
  secretRef: tracker-token
---
apiVersion: platform.agentidp.io/v1beta1
kind: MemoryBinding
metadata:
  name: release-notes
  namespace: %[1]s
spec:
  agentRef: %[2]s
  memoryClassRef: pgvector-dev
  scope: session
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %[2]s
  namespace: %[1]s
spec:
  purpose: "Plans release work for the platform team"
  harness:
    type: Declarative
    systemMessage: "You plan releases."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: planner-key
  tools:
  - name: tracker
    kind: RemoteMCPServer
    toolBindingRef: tracker-binding
  guardrails:
    policyRef: release-guardrails
`, testNamespace, agentName, mockMCPURL, kagentAPIVersion()))

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentcard", agentName, "-o",
				`jsonpath={.status.policies.guardrail}|{.status.permissionsSummary.dlp}|`+
					`{.status.capabilities[0].name}:{.status.capabilities[0].credentialSource}:{.status.capabilities[0].bound}|`+
					`{.status.memoryBindings[0].name}:{.status.memoryBindings[0].ready}|{.status.riskScore}`))
			g.Expect(err).NotTo(HaveOccurred())
			// risk now: not sandboxed +20, prompt injection off +10 (policy present, egress deny, DLP secrets).
			g.Expect(out).To(Equal("release-guardrails|secrets|tracker:secret:true|release-notes:true|30"))
		}, cardTimeout, 5*time.Second).Should(Succeed())
	})

	It("matches metering sums exactly, and the gateway serves the aggregated card as the agent's A2A card", func() {
		By("writing known usage rows: two billable LiteLLM costs and one audit-only guardian row that must not count")
		_, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "exec", "deployment/usage-postgres", "--",
			"psql", "-U", "usage", "-d", "usage", "-v", "ON_ERROR_STOP=1", "-c", fmt.Sprintf(`
INSERT INTO usage_events (idempotency_key, ts, tenant, agent, meter, value, source) VALUES
  ('e2e-m22-a', now(), '', '%[1]s', 'usd_cost', 0.123456, 'litellm'),
  ('e2e-m22-b', now(), '', '%[1]s', 'usd_cost', 0.000789, 'litellm'),
  ('e2e-m22-c', now(), '', '%[1]s', 'usd_cost', 5.000000, 'guardian')
ON CONFLICT DO NOTHING;`, agentAlias)))
		Expect(err).NotTo(HaveOccurred())

		sqlSum, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "exec", "deployment/usage-postgres", "--",
			"psql", "-U", "usage", "-d", "usage", "-t", "-A", "-c", fmt.Sprintf(
				`SELECT round(sum(value)::numeric, 6) FROM usage_events WHERE agent = '%s' AND meter = 'usd_cost' AND source = 'litellm';`, agentAlias)))
		Expect(err).NotTo(HaveOccurred())
		sqlSum = strings.TrimSpace(sqlSum)
		Expect(sqlSum).To(Equal("0.124245"))

		By("waiting for the card's cost to equal the metering sum")
		var cardCost string
		Eventually(func(g Gomega) {
			raw := cardField(`{.status.costToDateUSD}`)
			g.Expect(raw).NotTo(BeEmpty())
			q, parseErr := resource.ParseQuantity(raw)
			g.Expect(parseErr).NotTo(HaveOccurred())
			cardCost = q.AsDec().String()
			g.Expect(cardCost).To(Equal(sqlSum))
		}, cardTimeout, 5*time.Second).Should(Succeed())

		By("fetching the agent's discovery document through the gateway")
		cardURL := fmt.Sprintf("%s/a2a/%s/%s/.well-known/agent-card.json", gatewayEndpoint, testNamespace, agentName)
		var doc struct {
			Name         string `json:"name"`
			Description  string `json:"description"`
			URL          string `json:"url"`
			Version      string `json:"version"`
			Capabilities struct {
				Extensions []struct {
					URI    string `json:"uri"`
					Params struct {
						RiskScore     int    `json:"riskScore"`
						CostToDateUSD string `json:"costToDateUSD"`
						Policies      struct {
							Guardrail string `json:"guardrail"`
						} `json:"policies"`
					} `json:"params"`
				} `json:"extensions"`
			} `json:"capabilities"`
			Skills []struct {
				ID string `json:"id"`
			} `json:"skills"`
		}
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--",
				"curl", "-sS", "-m", "10", "-D", "/dev/stderr", cardURL))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.ToLower(out)).To(ContainSubstring("x-agentidp-card-source: agentcard"), "the document must come from the AgentCard, not the agent pod")
			body := out[strings.Index(out, "{"):]
			g.Expect(json.Unmarshal([]byte(body), &doc)).To(Succeed(), body)
			g.Expect(doc.Capabilities.Extensions).To(HaveLen(1))
			g.Expect(doc.Capabilities.Extensions[0].Params.CostToDateUSD).To(Equal(sqlSum))
		}, 60*time.Second, 3*time.Second).Should(Succeed())

		Expect(doc.Name).To(Equal(agentName))
		Expect(doc.Description).To(Equal("Plans release work for the platform team"))
		Expect(doc.URL).To(Equal(fmt.Sprintf("%s/a2a/%s/%s/", gatewayEndpoint, testNamespace, agentName)))
		Expect(doc.Version).To(Equal(cardField(`{.status.agentGeneration}`)))
		Expect(doc.Skills).To(HaveLen(1))
		Expect(doc.Skills[0].ID).To(Equal("tracker"))
		ext := doc.Capabilities.Extensions[0]
		Expect(ext.URI).To(Equal("https://agentidp.io/a2a/extensions/agent-card/v1"))
		Expect(fmt.Sprint(ext.Params.RiskScore)).To(Equal(cardField(`{.status.riskScore}`)))
		Expect(ext.Params.Policies.Guardrail).To(Equal("release-guardrails"))
	})

	It("garbage-collects the card with its agent", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", agentName, "--wait=true", "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentcard", agentName))
			g.Expect(err).To(HaveOccurred())
		}, 60*time.Second, 2*time.Second).Should(Succeed())
	})
})

func applyManifestM22(manifest string) {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	Expect(err).NotTo(HaveOccurred())
}
