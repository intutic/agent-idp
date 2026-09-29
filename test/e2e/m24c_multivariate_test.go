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
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M24c: the multivariate ("black-box") anomaly models. Two identical agents get the same seeded
// week — four to eight calls a minute, each the size of a real turn give or take a fifth — and
// then the same live minute: two calls, each three times the usual size. The minute's totals
// are what a usual minute spends (fewer, bigger calls), so the per-metric EWMA agent sees no
// burst on any series; the isolation-forest agent sees a minute unlike any in its week, flags
// it, and the Event and the stored row say which features moved and by how much.
//
// History is seeded straight into usage-postgres (seven days of an agent's own traffic cannot
// be generated live), from the per-call sizes a real turn through this cluster measures.
var _ = Describe("M24c: multivariate anomaly model (fewer, bigger calls at an unchanged token budget: invisible to ewma, flagged by iforest with the features that moved)", Ordered, func() {
	const (
		testNamespace   = "e2e-m24c"
		ewmaAgent       = "flat"
		forestAgent     = "forest"
		apiKeySecret    = "m24c-key"
		curlPod         = "e2e-m24c-curl"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		// bigCalls at bigFactor times a turn's tokens spend what the seeded week's ~six calls a
		// minute spend.
		bigCalls  = 2
		bigFactor = 3
	)
	alias := func(agent string) string { return fmt.Sprintf("ma-%s-%s", testNamespace, agent) }
	psql := func(sql string) string {
		out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deployment/usage-postgres", "--",
			"psql", "-U", "usage", "-d", "usage", "-v", "ON_ERROR_STOP=1", "-Atc", sql))
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	clearHistory := func() {
		for _, a := range []string{ewmaAgent, forestAgent} {
			psql(fmt.Sprintf(`DELETE FROM usage_events WHERE agent = '%[1]s'; DELETE FROM agent_anomalies WHERE agent = '%[1]s';`, alias(a)))
		}
	}
	send := func(agent, text string, n int) {
		script := fmt.Sprintf(`for i in $(seq %d); do curl -sS -m 60 -o /dev/null -X POST %s/a2a/%s/%s/ `+gatewayAuthShell()+` -H 'Content-Type: application/json' `+
			`-d "{\"jsonrpc\":\"2.0\",\"id\":\"$i\",\"method\":\"message/send\",\"params\":{\"message\":{\"role\":\"user\",`+
			`\"parts\":[{\"kind\":\"text\",\"text\":\"%s\"}],\"messageId\":\"m24c-$i-$(date +%%s%%N)\"}}}" & done; wait`,
			n, gatewayEndpoint, testNamespace, agent, text)
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "sh", "-c", script))
		Expect(err).NotTo(HaveOccurred())
	}
	anomalyEvents := func(agent string) string {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "events",
			"--field-selector", "reason=AnomalyDetected,involvedObject.name="+agent, "-o", "jsonpath={range .items[*]}{.message}{\"\\n\"}{end}"))
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	// A real turn's metered sizes, measured in BeforeAll: tokens in, tokens out, USD.
	var turnIn, turnOut, turnUSD float64
	var turnText string

	BeforeAll(func() {
		clearHistory()
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", apiKeySecret,
			"-n", testNamespace, "--from-literal=api-key=sk-dummy-mockllm-not-real"))
		Expect(err).NotTo(HaveOccurred())
		manifest := fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  restartPolicy: Never
  containers:
  - name: curl
    image: curlimages/curl:8.11.1
    command: ["sleep", "3600"]
---
apiVersion: platform.agentidp.io/v1beta1
kind: TelemetryPolicy
metadata: {name: ewma, namespace: %[2]s}
spec:
  analytics: {model: ewma}
---
apiVersion: platform.agentidp.io/v1beta1
kind: TelemetryPolicy
metadata: {name: forest, namespace: %[2]s}
spec:
  analytics: {model: iforest}
`, curlPod, testNamespace)
		for agent, policy := range map[string]string{ewmaAgent: "ewma", forestAgent: "forest"} {
			manifest += fmt.Sprintf(`---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %s, namespace: %s}
spec:
  harness:
    type: Declarative
    systemMessage: "Answer in one word."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  telemetry:
    policyRef: %s
`, agent, testNamespace, apiKeySecret, policy)
		}
		Eventually(func() error {
			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(manifest)
			_, err := utils.Run(cmd)
			return err
		}, 15*time.Second, time.Second).Should(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
		for _, agent := range []string{ewmaAgent, forestAgent} {
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agent, "-o",
					`jsonpath={.status.conditions[?(@.type=="ModelReady")].status}{.status.conditions[?(@.type=="HarnessReady")].status}{.status.conditions[?(@.type=="GatewayReady")].status}`))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(Equal("TrueTrueTrue"))
			}, 180*time.Second, 3*time.Second).Should(Succeed())
			Eventually(func(g Gomega) {
				out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "curl", "-sS", "-m", "30",
					"-X", "POST", fmt.Sprintf("%s/a2a/%s/%s/", gatewayEndpoint, testNamespace, agent), "-H", gatewayAuthHeader(), "-H", "Content-Type: application/json",
					"-d", `{"jsonrpc":"2.0","id":"w","method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":"warm"}],"messageId":"warm-`+agent+`"}}}`))
				g.Expect(out).To(ContainSubstring("mockllm-echo"))
			}, 90*time.Second, 5*time.Second).Should(Succeed())
		}

		By("measuring one real turn's metered sizes")
		Eventually(func(g Gomega) {
			row := psql(fmt.Sprintf(`SELECT COALESCE(max(value) FILTER (WHERE meter = 'tokens_in'), 0), COALESCE(max(value) FILTER (WHERE meter = 'tokens_out'), 0), COALESCE(max(value) FILTER (WHERE meter = 'usd_cost'), 0)
FROM usage_events WHERE agent = '%s' AND source = 'litellm'`, alias(forestAgent)))
			parts := strings.Split(row, "|")
			g.Expect(parts).To(HaveLen(3))
			turnIn, _ = strconv.ParseFloat(parts[0], 64)
			turnOut, _ = strconv.ParseFloat(parts[1], 64)
			turnUSD, _ = strconv.ParseFloat(parts[2], 64)
			g.Expect(turnIn).To(BeNumerically(">", 0))
			g.Expect(turnOut).To(BeNumerically(">", 0))
		}, 90*time.Second, 5*time.Second).Should(Succeed())
		// mockllm echoes the user text, and the text is metered on both sides at about a token
		// per eight characters each (measured live: 160 more characters, 20 more tokens in and
		// 21 more out), so 4·(bigFactor−1)·(in+out) more characters make a turn bigFactor times
		// the size.
		turnText = strings.Repeat("x", int(4*(bigFactor-1)*(turnIn+turnOut))+len("warm"))
		_, _ = fmt.Fprintf(GinkgoWriter, "a turn meters %.0f in, %.0f out, $%g; the big turn's text is %d characters\n", turnIn, turnOut, turnUSD, len(turnText))

		By("seeding the same week for both agents: 4-8 calls a minute, each within a fifth of a real turn")
		clearHistory()
		for _, agent := range []string{ewmaAgent, forestAgent} {
			// Minute i has 4 + i%5 calls; its calls are (0.8 + 0.4·(i%7)/6) times a turn.
			psql(fmt.Sprintf(`
INSERT INTO usage_events (idempotency_key, ts, tenant, agent, session, meter, value, source)
SELECT 'seed-' || meter || '-' || i || '-' || k, m, 'e2e', '%[1]s', '', meter,
       CASE meter WHEN 'tokens_in' THEN round(%[2]f * f) WHEN 'tokens_out' THEN round(%[3]f * f) ELSE %[4]f * f END, 'litellm'
FROM (SELECT m, i, 0.8 + 0.4 * (i %% 7) / 6.0 AS f, 4 + i %% 5 AS calls
      FROM generate_series(now() - interval '7 days', now() - interval '1 minute', interval '1 minute') WITH ORDINALITY AS g(m, i)) AS minutes,
     LATERAL generate_series(1, calls) AS k,
     unnest(CASE WHEN %[4]f > 0 THEN ARRAY['tokens_in', 'tokens_out', 'usd_cost'] ELSE ARRAY['tokens_in', 'tokens_out'] END) AS meter;`,
				alias(agent), turnIn, turnOut, turnUSD))
		}
		Expect(psql(fmt.Sprintf(`SELECT count(*) > 100000 FROM usage_events WHERE agent = '%s'`, alias(forestAgent)))).To(Equal("t"))
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=true", "--timeout=180s"))
		clearHistory()
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			for _, a := range []string{ewmaAgent, forestAgent} {
				_, _ = fmt.Fprintf(GinkgoWriter, "%s anomalies:\n%s\nrecent minutes:\n%s\n", a,
					psql(fmt.Sprintf(`SELECT * FROM agent_anomalies WHERE agent = '%s'`, alias(a))),
					psql(fmt.Sprintf(`SELECT date_trunc('minute', ts), meter, count(*), sum(value) FROM usage_events WHERE agent = '%s' AND ts > now() - interval '6 minutes' GROUP BY 1, 2 ORDER BY 1, 2`, alias(a))))
			}
			out, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deployment/agentidp-controller-manager", "-c", "manager", "--tail=30"))
			_, _ = fmt.Fprintf(GinkgoWriter, "operator log tail:\n%s\n", out)
		}
	})

	It("flags fewer, bigger calls under iforest with the features that moved, and ewma sees nothing", func() {
		time.Sleep(time.Until(time.Now().Truncate(time.Minute).Add(time.Minute + 2*time.Second)))
		send(ewmaAgent, turnText, bigCalls)
		send(forestAgent, turnText, bigCalls)

		var events string
		Eventually(func(g Gomega) {
			events = anomalyEvents(forestAgent)
			g.Expect(events).To(And(ContainSubstring("unlike the agent's last week"), ContainSubstring("model iforest")))
		}, 4*time.Minute, 10*time.Second).Should(Succeed())
		_, _ = fmt.Fprintf(GinkgoWriter, "iforest Event: %s\n", events)

		row := psql(fmt.Sprintf(`SELECT metric, model, attribution FROM agent_anomalies WHERE agent = '%s' ORDER BY bucket_start DESC LIMIT 1`, alias(forestAgent)))
		parts := strings.SplitN(row, "|", 3)
		Expect(parts).To(HaveLen(3), row)
		Expect(parts[1]).To(Equal("iforest"))
		var attribution map[string]float64
		Expect(json.Unmarshal([]byte(parts[2]), &attribution)).To(Succeed(), row)
		// What moved: each call's size (in and out, and its cost), and how many calls there were.
		Expect(attribution["calls"]+attribution["tokens_in_per_call"]+attribution["tokens_out_per_call"]+attribution["usd_per_call"]).
			To(BeNumerically(">", 0.95), "the blocks feature did not move: %v", attribution)
		Expect(parts[0]).To(BeElementOf("calls", "tokens_in_per_call", "tokens_out_per_call", "usd_per_call"))

		// The ewma agent has judged the same minute (both reconcile on the same cadence); one
		// more pass for good measure.
		time.Sleep(90 * time.Second)
		Expect(anomalyEvents(ewmaAgent)).To(BeEmpty(), "the minute's totals are an ordinary minute's")
		Expect(psql(fmt.Sprintf(`SELECT count(*) FROM agent_anomalies WHERE agent = '%s'`, alias(ewmaAgent)))).To(Equal("0"))
	})
})
