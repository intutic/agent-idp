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
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M9b: billing export. Two sandboxed agents in a namespace whose Tenant carries a
// billingAccountRef — one on the namespace-default TelemetryPolicy exporting to OpenMeter's
// wire format, one on an explicit policy exporting to Lago's — talk through the gateway; every
// billing-authoritative usage row of theirs reaches mock-billing exactly once, under the
// tenant's billing account as subject, with sums equal to usage-postgres; a usage-ingest
// restart in between re-posts nothing that was already accepted. A third agent under a tenant
// with no billingAccountRef keeps its rows unexported, and its policy says so.
var _ = Describe("M9b: billing export (TelemetryPolicy.spec.billing → usage_events outbox → OpenMeter/Lago wire formats, once each; sandbox_seconds metered)", Ordered, func() {
	const (
		testNamespace   = "e2e-m9b"
		quietNamespace  = "e2e-m9b-nobill"
		tenantName      = "e2e-m9b-tenant"
		quietTenant     = "e2e-m9b-nobill-tenant"
		billingAccount  = "acct-e2e-m9b"
		operatorNS      = "agentidp-system"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		mockBilling     = "http://mock-billing.agentidp-system.svc.cluster.local:8080"
		tokenSecret     = "billing-token"
		guardrailPolicy = "e2e-m9b-guardrails"
		openMeterAgent  = "om-agent"
		lagoAgent       = "lago-agent"
		lagoPolicy      = "e2e-m9b-lago"
		quietAgent      = "unbilled-agent"
		apiKeySecret    = "sandbox-key"
	)
	// The token the chart's mock-billing checks (values testDoubles.mockBilling.token).
	const billingToken = "e2e-billing-token-not-real"

	psql := func(query string) string {
		out, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "exec", "deployment/usage-postgres", "--",
			"psql", "-U", "usage", "-d", "usage", "-t", "-A", "-c", query))
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	type receivedEvent struct {
		Format  string            `json:"format"`
		ID      string            `json:"id"`
		Subject string            `json:"subject"`
		Meter   string            `json:"meter"`
		Value   float64           `json:"value"`
		Props   map[string]string `json:"properties"`
		Time    string            `json:"time"`
		Request int               `json:"request"`
	}
	// since is when this run's traffic starts, in Unix seconds (set by the first spec).
	var since int64
	received := func(g Gomega, agentAlias string) []receivedEvent {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "sh", "-c",
			fmt.Sprintf(`curl -sS -m 10 '%s/received?agent=%s'`, mockBilling, agentAlias)))
		g.Expect(err).NotTo(HaveOccurred())
		var events []receivedEvent
		g.Expect(json.Unmarshal([]byte(out), &events)).To(Succeed(), "mock-billing answered %q", out)
		return events
	}
	agentManifest := func(name, namespace, policyRef, guardrails string) string {
		telemetry := ""
		if policyRef != "" {
			telemetry = "  telemetry:\n    policyRef: " + policyRef + "\n"
		}
		return fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: Custom
    image: ghcr.io/intutic/harness-echo:dev
    systemMessage: "e2e-m9b %s"
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  sandbox:
    enabled: true
    ttlSeconds: 1800
  guardrails:
    policyRef: %s
%s`, name, namespace, name, apiKeySecret, guardrails, telemetry)
	}

	BeforeAll(func() {
		for _, ns := range []string{testNamespace, quietNamespace} {
			_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
			Expect(err).NotTo(HaveOccurred())
			_, err = utils.Run(exec.Command("kubectl", "-n", ns, "create", "secret", "generic", apiKeySecret, "--from-literal=api-key=sk-dummy-mockllm-not-real"))
			Expect(err).NotTo(HaveOccurred())
			_, err = utils.Run(exec.Command("kubectl", "-n", ns, "create", "secret", "generic", tokenSecret, "--from-literal=token="+billingToken))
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
`, guardrailPolicy, ns))
		}
		By("binding each namespace to its Tenant: one with a billing account, one without")
		onboardNamespaceForKagent(testNamespace, tenantName)
		onboardNamespaceForKagent(quietNamespace, quietTenant)
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata:
  name: %s
spec:
  billingAccountRef: %s
`, tenantName, billingAccount))

		By("the namespace default exports to OpenMeter's format; an explicit policy exports to Lago's; the quiet namespace's default bills too")
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: TelemetryPolicy
metadata:
  name: e2e-m9b-openmeter
  namespace: %[1]s
spec:
  default: true
  billing:
    exporter: openmeter
    endpoint: %[2]s
    credentialSecretRef: %[3]s
---
apiVersion: platform.agentidp.io/v1beta1
kind: TelemetryPolicy
metadata:
  name: %[4]s
  namespace: %[1]s
spec:
  billing:
    exporter: lago
    endpoint: %[2]s
    credentialSecretRef: %[3]s
    meters: [tokens_in, usd_cost, sandbox_seconds]
---
apiVersion: platform.agentidp.io/v1beta1
kind: TelemetryPolicy
metadata:
  name: e2e-m9b-unbilled
  namespace: %[5]s
spec:
  default: true
  billing:
    exporter: openmeter
    endpoint: %[2]s
    credentialSecretRef: %[3]s
`, testNamespace, mockBilling, tokenSecret, lagoPolicy, quietNamespace))

		By("starting the curl pod every gateway and mock-billing request goes through, one per namespace")
		for _, ns := range []string{testNamespace, quietNamespace} {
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
`, curlPodNameM15, ns))
				_, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
			}, 15*time.Second, time.Second).Should(Succeed())
			_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=60s"))
			Expect(err).NotTo(HaveOccurred())
		}

		applyManifestM15(agentManifest(openMeterAgent, testNamespace, "", guardrailPolicy))
		applyManifestM15(agentManifest(lagoAgent, testNamespace, lagoPolicy, guardrailPolicy))
		applyManifestM15(agentManifest(quietAgent, quietNamespace, "", guardrailPolicy))
	})

	AfterAll(func() {
		for _, ns := range []string{testNamespace, quietNamespace} {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenantName, quietTenant, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "get", "telemetrypolicies", "-A", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "TelemetryPolicies:\n%s\n", out)
			logs, _ := utils.Run(exec.Command("kubectl", "-n", operatorNS, "logs", "deployment/usage-ingest", "--tail=60"))
			_, _ = fmt.Fprintf(GinkgoWriter, "usage-ingest logs:\n%s\n", logs)
			rows := psql(`SELECT agent, meter, source, value, exported_at FROM usage_events WHERE agent LIKE 'ma-e2e-m9b%' ORDER BY ts;`)
			_, _ = fmt.Fprintf(GinkgoWriter, "usage_events:\n%s\n", rows)
		}
	})

	It("reports BillingReady per policy: subjects resolved where the tenant has a billing account, NoBillingAccountRef where not", func() {
		for _, policy := range []struct{ ns, name, reason, status string }{
			{testNamespace, "e2e-m9b-openmeter", "SubjectsResolved", "True"},
			{testNamespace, lagoPolicy, "SubjectsResolved", "True"},
			{quietNamespace, "e2e-m9b-unbilled", "NoBillingAccountRef", "False"},
		} {
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", policy.ns, "get", "telemetrypolicy", policy.name, "-o",
					`jsonpath={.status.conditions[?(@.type=="BillingReady")].status}/{.status.conditions[?(@.type=="BillingReady")].reason}`))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(Equal(policy.status+"/"+policy.reason), "policy %s/%s", policy.ns, policy.name)
			}, 90*time.Second, 3*time.Second).Should(Succeed())
		}
		By("the operator projected the policies' tokens into billing-credentials for usage-ingest")
		out, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "get", "secret", "billing-credentials", "-o", "jsonpath={.data}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring(testNamespace + "--e2e-m9b-openmeter"))
		Expect(out).To(ContainSubstring(testNamespace + "--" + lagoPolicy))
	})

	It("exports each billed agent's usage exactly once in its policy's wire format, under the tenant's billing account, with sums equal to usage-postgres", func() {
		aliases := map[string]string{openMeterAgent: fmt.Sprintf("ma-%s-%s", testNamespace, openMeterAgent), lagoAgent: fmt.Sprintf("ma-%s-%s", testNamespace, lagoAgent)}
		// This run's usage only: usage-postgres keeps every earlier run's rows for the same agents,
		// while mock-billing holds only what it received since it last started (a bootstrap
		// restarts it). Whole seconds, since Lago's timestamp is one.
		var err error
		since, err = strconv.ParseInt(psql(`SELECT extract(epoch FROM date_trunc('second', now()))::bigint;`), 10, 64)
		Expect(err).NotTo(HaveOccurred())
		for _, agent := range []string{openMeterAgent, lagoAgent} {
			endpoint := waitForGatewayEndpointM15(testNamespace, agent, gatewayEndpoint)
			expectGatewayAgentCardM15(testNamespace, endpoint, agent)
			for i := 1; i <= 2; i++ {
				reply := curlGatewayM15(testNamespace, endpoint, fmt.Sprintf(`{"jsonrpc":"2.0","id":"%d","method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":"bill me %d"}],"messageId":"m%d"}}}`, i, i, i))
				Expect(reply).To(ContainSubstring(`"result"`), reply)
			}
		}

		By("waiting for usage-ingest to post every billing-authoritative row and mark it exported")
		for agent, alias := range aliases {
			Eventually(func(g Gomega) {
				total := psql(fmt.Sprintf(`SELECT count(*) FROM usage_events WHERE agent = '%s' AND source = 'litellm' AND ts >= to_timestamp(%d);`, alias, since))
				g.Expect(total).NotTo(Equal("0"), "no metered rows yet for %s", agent)
				unexported := psql(fmt.Sprintf(`SELECT count(*) FROM usage_events WHERE agent = '%s' AND exported_at IS NULL;`, alias))
				g.Expect(unexported).To(Equal("0"), "%s still has unexported rows", agent)
			}, 3*time.Minute, 5*time.Second).Should(Succeed())
		}

		By("what mock-billing received equals what usage-postgres holds, per meter, once each, in the right format")
		for agent, alias := range aliases {
			format, meters := "openmeter", []string{"tokens_in", "tokens_out", "usd_cost"}
			if agent == lagoAgent {
				format, meters = "lago", []string{"tokens_in", "usd_cost"}
			}
			Eventually(func(g Gomega) {
				var events []receivedEvent
				for _, e := range received(g, alias) {
					t, err := time.Parse(time.RFC3339Nano, e.Time)
					g.Expect(err).NotTo(HaveOccurred(), "event %s time %q", e.ID, e.Time)
					if t.Unix() >= since {
						events = append(events, e)
					}
				}
				g.Expect(events).NotTo(BeEmpty())
				ids := map[string]int{}
				for _, e := range events {
					ids[e.ID]++
					g.Expect(e.Format).To(Equal(format), "event %s", e.ID)
					g.Expect(e.Subject).To(Equal(billingAccount), "the tenant's billingAccountRef is the subject")
					g.Expect(ids[e.ID]).To(Equal(1), "event %s was received twice", e.ID)
				}
				for _, meter := range meters {
					want := psql(fmt.Sprintf(`SELECT coalesce(sum(value),0) FROM usage_events WHERE agent = '%s' AND meter = '%s' AND source = 'litellm' AND ts >= to_timestamp(%d);`, alias, meter, since))
					wantValue, err := strconv.ParseFloat(want, 64)
					g.Expect(err).NotTo(HaveOccurred())
					var got float64
					for _, e := range events {
						if e.Meter == meter {
							got += e.Value
						}
					}
					g.Expect(got).To(BeNumerically("~", wantValue, 1e-6), "%s %s: billing has %v, postgres %v", agent, meter, got, wantValue)
				}
				if agent == lagoAgent {
					for _, e := range events {
						g.Expect(e.Meter).NotTo(Equal("tokens_out"), "the Lago policy leaves tokens_out out")
					}
				}
			}, 60*time.Second, 3*time.Second).Should(Succeed())
		}
	})

	It("meters sandbox_seconds for a running sandbox and exports it too", func() {
		alias := fmt.Sprintf("ma-%s-%s", testNamespace, lagoAgent)
		Eventually(func(g Gomega) {
			rows := psql(fmt.Sprintf(`SELECT count(*) FROM usage_events WHERE agent = '%s' AND meter = 'sandbox_seconds' AND source = 'operator' AND value = 60 AND ts >= to_timestamp(%d);`, alias, since))
			g.Expect(rows).NotTo(Equal("0"), "no sandbox_seconds row for the running sandbox yet")
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			events := received(g, alias)
			var seconds float64
			for _, e := range events {
				if e.Meter == "sandbox_seconds" {
					seconds += e.Value
				}
			}
			g.Expect(seconds).To(BeNumerically(">=", 60))
		}, 90*time.Second, 3*time.Second).Should(Succeed())
	})

	It("re-posts nothing after a usage-ingest restart: accepted rows were marked before the crash could lose them", func() {
		alias := fmt.Sprintf("ma-%s-%s", testNamespace, openMeterAgent)
		var before int
		Eventually(func(g Gomega) {
			before = len(received(g, alias))
			g.Expect(before).To(BeNumerically(">", 0))
			g.Expect(psql(fmt.Sprintf(`SELECT count(*) FROM usage_events WHERE agent = '%s' AND exported_at IS NULL;`, alias))).To(Equal("0"))
		}, 60*time.Second, 3*time.Second).Should(Succeed())

		_, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "rollout", "restart", "deployment/usage-ingest"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", operatorNS, "rollout", "status", "deployment/usage-ingest", "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())

		Consistently(func(g Gomega) {
			events := received(g, alias)
			ids := map[string]bool{}
			for _, e := range events {
				g.Expect(ids[e.ID]).To(BeFalse(), "event %s was posted again after the restart", e.ID)
				ids[e.ID] = true
			}
		}, 75*time.Second, 15*time.Second).Should(Succeed())
	})

	It("keeps an agent's usage unexported when its tenant has no billingAccountRef", func() {
		alias := fmt.Sprintf("ma-%s-%s", quietNamespace, quietAgent)
		endpoint := waitForGatewayEndpointM15(quietNamespace, quietAgent, gatewayEndpoint)
		expectGatewayAgentCardM15(quietNamespace, endpoint, quietAgent)
		reply := curlGatewayM15(quietNamespace, endpoint, `{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":"free ride"}],"messageId":"m1"}}}`)
		Expect(reply).To(ContainSubstring(`"result"`), reply)

		Eventually(func(g Gomega) {
			g.Expect(psql(fmt.Sprintf(`SELECT count(*) FROM usage_events WHERE agent = '%s' AND source = 'litellm';`, alias))).NotTo(Equal("0"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
		Consistently(func(g Gomega) {
			exported := psql(fmt.Sprintf(`SELECT count(*) FROM usage_events WHERE agent = '%s' AND exported_at IS NOT NULL;`, alias))
			g.Expect(exported).To(Equal("0"), "rows without a billing subject must stay in the outbox")
			g.Expect(received(g, alias)).To(BeEmpty())
		}, 45*time.Second, 15*time.Second).Should(Succeed())
	})
})
