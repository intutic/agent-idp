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

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/intutic/agent-idp/test/utils"
)

// M9's scenario: a real chat request through a ManagedAgent's LiteLLM virtual key produces
// an OTel span that flows Collector -> usage-ingest -> usage-postgres as UsageEvents keyed
// to that agent's KeyAlias, and the operator rolls those events up per agent (originally onto
// an AgentSession; since M16 per-session rollups need a session-tagged call, so this gate ends
// on the AgentCard's cost to date instead — see the note at the rollup step). Verified live against a real kind cluster (LiteLLM
// v1.97.0, otelcol-contrib 0.158.0, Aug 2026) while building this pipeline — including two
// real bugs this exact scenario caught: the OTel Collector's otlphttp exporter
// gzip-compresses by default (usage-ingest had to learn to decompress, not just accept raw
// protobuf) and LiteLLM's tenant/agent identity attributes live under a "metadata." prefix
// (metadata.user_api_key_team_id / metadata.user_api_key_alias), not the bare
// user_api_key_team_id/user_api_key_alias names the OTel GenAI semconv docs would suggest —
// see pkg/metering/mapper.go's attribute-key doc for the full detail.
//
// Assumes hack/kind/bootstrap.sh already stood up the cluster (LiteLLM + otel-collector +
// usage-ingest + usage-postgres, kagent, mockllm, our operator with LITELLM_BASE_URL/
// USAGE_POSTGRES_DSN set) — see m4_kagent_test.go's doc for why this suite skips the shared
// BeforeSuite's manager rebuild/reload.
var _ = Describe("M9: metering (OTel span -> UsageEvent -> Postgres -> operator rollup)", Ordered, func() {
	const (
		testNamespace   = "e2e-m9"
		tenantName      = "e2e-m9-tenant"
		agentName       = "metered-agent"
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
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagents,agentcards", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "ManagedAgent/AgentSession objects:\n%s\n", out)
			logs, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deployment/usage-ingest", "--tail=100"))
			_, _ = fmt.Fprintf(GinkgoWriter, "usage-ingest logs:\n%s\n", logs)
		}
	})

	It("meters a real request end-to-end and rolls it up per agent", func() {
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

		By("invoking the agent so LiteLLM records a real request through this agent's virtual key")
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
			`"parts":[{"kind":"text","text":"e2e-m9-probe"}],"messageId":"e2e-m9-1"}}}'`, endpoint)
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "run", "e2e-m9-curl", "-n", testNamespace,
				"--image=curlimages/curl:latest", "--restart=Never", "--rm", "-i", "--command", "--",
				"sh", "-c", script))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("mockllm-echo: e2e-m9-probe"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		agentAlias := fmt.Sprintf("ma-%s-%s", testNamespace, agentName)
		By("confirming a tokens_in UsageEvent landed in usage-postgres, attributed to this agent's KeyAlias")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deployment/usage-postgres", "--",
				"psql", "-U", "usage", "-d", "usage", "-t", "-A", "-c",
				fmt.Sprintf(`SELECT value FROM usage_events WHERE agent = '%s' AND meter = 'tokens_in' AND source = 'litellm' LIMIT 1;`, agentAlias)))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).NotTo(BeEmpty(), "no tokens_in row yet for agent %s", agentAlias)
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		// Since M16 an AgentSession rolls up only the usage_events tagged with its own session
		// id, and only sandboxed agents' calls carry one (guardian injects it — see
		// m16_telemetry_test.go's note on kagent-routed attribution). This kagent-routed agent's
		// calls are attributed to the agent, not a session, so the operator-side rollup this
		// gate ends on is the per-agent one: the AgentCard's cost to date (M22).
		// kagent 1.0 calls the model with each session's own key (AgentSessionReconciler), so its
		// rows name their session; kagent 0.10 has no such key.
		_, crdErr := utils.Run(exec.Command("kubectl", "get", "crd", "agenttemplates.api.kagent.dev"))
		kagentV1 := crdErr == nil
		By("S4: a second turn under a different contextId is attributed to its own session")
		script2 := fmt.Sprintf(`curl -sS -X POST %s `+gatewayAuthShell()+` -H "Content-Type: application/json" `+
			`-d '{"jsonrpc":"2.0","id":"2","method":"message/send","params":{"message":{"role":"user","contextId":"e2e-m9-ctx-two",`+
			`"parts":[{"kind":"text","text":"e2e-m9-probe-two"}],"messageId":"e2e-m9-2"}}}'`, endpoint)
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "run", "e2e-m9-curl-two", "-n", testNamespace,
				"--image=curlimages/curl:latest", "--restart=Never", "--rm", "-i", "--command", "--",
				"sh", "-c", script2))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("mockllm-echo: e2e-m9-probe-two"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			names, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions", "-l", "platform.agentidp.io/agent="+agentName,
				"-o", `jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			sessions := strings.Fields(names)
			g.Expect(sessions).To(HaveLen(2), "one AgentSession per contextId: %q", names)
			out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deployment/usage-postgres", "--",
				"psql", "-U", "usage", "-d", "usage", "-t", "-A", "-c",
				fmt.Sprintf(`SELECT DISTINCT session FROM usage_events WHERE agent = '%s' AND meter = 'tokens_in' AND source = 'litellm' AND ts > now() - interval '10 minutes';`, agentAlias)))
			g.Expect(err).NotTo(HaveOccurred())
			if kagentV1 {
				g.Expect(strings.Fields(out)).To(ConsistOf(sessions[0], sessions[1]),
					"every metered row of a kagent 1.0 agent names its session — the session key's alias carries it; out=%q", out)
			} else {
				// kagent 0.10 calls the model with the agent's own key, so its rows name no session.
				g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "a kagent 0.10 agent's calls are attributed to the agent only; out=%q", out)
			}
		}, 90*time.Second, 3*time.Second).Should(Succeed())

		By("waiting for the operator's per-agent rollup to reflect the metered request")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentcard", agentName,
				"-o", `jsonpath={.status.costToDateUSD}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(BeEmpty())
			cost, parseErr := resource.ParseQuantity(out)
			g.Expect(parseErr).NotTo(HaveOccurred())
			g.Expect(cost.Sign()).To(Equal(1), "cost to date %s", out)
		}, 150*time.Second, 5*time.Second).Should(Succeed())
	})
})
