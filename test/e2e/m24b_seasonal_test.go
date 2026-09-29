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
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M24b (row 4): the seasonal anomaly model. Two identical agents get the same seeded week of
// history in usage_events — busy at this hour of the day (twelve calls a minute, every day),
// quiet otherwise — and the same quiet last two hours. Then both receive one ordinary busy-hour
// minute (ten calls): the agent judged by the hour-long EWMA baseline flags it as a burst, the
// agent judged by the seasonal model expects it and stays quiet. A real burst on the seasonal
// agent still flags, and the row and the Event name the model that judged.
//
// History is seeded straight into usage-postgres because the detector's baseline is seven days
// of the agent's own traffic and no test can generate that live.
var _ = Describe("M24b: seasonal anomaly model (a routine busy-hour minute is a burst to ewma and expected by seasonal; a real burst still flags, naming the model)", Ordered, func() {
	const (
		testNamespace   = "e2e-m24b"
		ewmaAgent       = "flat"
		seasonalAgent   = "rhythm"
		apiKeySecret    = "m24b-key"
		curlPod         = "e2e-m24b-curl"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		busyPerMinute   = 12
		routineCalls    = 10
		// The burst is sequential waves of concurrent calls, each call its own session: the
		// session broker mints new sessions a few a second and a Declarative agent serves one
		// conversation's turns one at a time, so neither sixty new sessions at once nor sixty
		// turns in one conversation land inside the gateway's 60 s client timeout (found live:
		// twenty of sixty, then two of sixty). Ten at once is the shape the routine minute proves.
		burstWaves     = 3
		burstWaveCalls = 12
		// burstMinLanded is what must reach the minute for the seasonal verdict to be a burst
		// at high sensitivity: over twice the seeded twelve a minute and four floors above it.
		burstMinLanded = 25
		// tokensPerCall is what a mockllm echo turn meters (in + out), measured live: the seeded
		// week must look like real traffic on every series the detector judges, not just calls.
		tokensPerCall = 45
	)
	alias := func(agent string) string { return fmt.Sprintf("ma-%s-%s", testNamespace, agent) }
	psql := func(sql string) string {
		out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deployment/usage-postgres", "--",
			"psql", "-U", "usage", "-d", "usage", "-v", "ON_ERROR_STOP=1", "-Atc", sql))
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	clearHistory := func() {
		for _, a := range []string{ewmaAgent, seasonalAgent} {
			psql(fmt.Sprintf(`DELETE FROM usage_events WHERE agent = '%[1]s'; DELETE FROM agent_anomalies WHERE agent = '%[1]s';`, alias(a)))
		}
	}
	agentURL := func(agent string) string { return fmt.Sprintf("%s/a2a/%s/%s/", gatewayEndpoint, testNamespace, agent) }
	// callScript sends n concurrent message/send calls, each opening a session of its own.
	callScript := func(agent string, n int, tag string) string {
		return fmt.Sprintf(`for i in $(seq %d); do curl -sS -m 60 -o /dev/null -X POST %s `+gatewayAuthShell()+` -H 'Content-Type: application/json' `+
			`-d "{\"jsonrpc\":\"2.0\",\"id\":\"$i\",\"method\":\"message/send\",\"params\":{\"message\":{\"role\":\"user\",`+
			`\"parts\":[{\"kind\":\"text\",\"text\":\"%s-$i\"}],\"messageId\":\"%s-$i-$(date +%%s)\"}}}" & done; wait`,
			n, agentURL(agent), tag, tag)
	}
	exec_ := func(script string) {
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "sh", "-c", script))
		Expect(err).NotTo(HaveOccurred())
	}
	anomalyEvents := func(agent string) string {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "events",
			"--field-selector", "reason=AnomalyDetected,involvedObject.name="+agent, "-o", "jsonpath={range .items[*]}{.message}{\"\\n\"}{end}"))
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	// seedWeek writes seven days of LiteLLM-attributed tokens_in rows for agent — one row per
	// call, valued like a real turn — at busyPerMinute during this hour and the next (so an hour
	// boundary during the run changes nothing), one a minute otherwise, and then one a minute
	// for the last two hours.
	seedWeek := func(agent string) {
		psql(fmt.Sprintf(`
INSERT INTO usage_events (idempotency_key, ts, tenant, agent, session, meter, value, source)
SELECT 'seed-' || m || '-' || k, m, 'e2e', '%[1]s', '', 'tokens_in', %[3]d, 'litellm'
FROM generate_series(now() - interval '7 days', now() - interval '2 hours', interval '1 minute') AS m,
     LATERAL generate_series(1, CASE WHEN extract(hour FROM m AT TIME ZONE 'UTC')::int IN
       (extract(hour FROM now() AT TIME ZONE 'UTC')::int, (extract(hour FROM now() AT TIME ZONE 'UTC')::int + 1) %% 24)
       THEN %[2]d ELSE 1 END) AS k;
INSERT INTO usage_events (idempotency_key, ts, tenant, agent, session, meter, value, source)
SELECT 'seed-lull-' || m, m, 'e2e', '%[1]s', '', 'tokens_in', %[3]d, 'litellm'
FROM generate_series(now() - interval '2 hours' + interval '1 minute', now() - interval '1 minute', interval '1 minute') AS m;`,
			alias(agent), busyPerMinute, tokensPerCall))
	}

	BeforeAll(func() {
		clearHistory()
		// A rerun can start while the previous run's namespace is still terminating (its Substrate
		// pool takes ~100 s to drain); the create below would fail on that "AlreadyExists".
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", apiKeySecret,
			"-n", testNamespace, "--from-literal=api-key=sk-dummy-mockllm-not-real"))
		Expect(err).NotTo(HaveOccurred())

		By("one policy per model, both at high sensitivity; the agents pick theirs by policyRef")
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
metadata:
  name: ewma
  namespace: %[2]s
spec:
  analytics: {sensitivity: high, model: ewma}
---
apiVersion: platform.agentidp.io/v1beta1
kind: TelemetryPolicy
metadata:
  name: seasonal
  namespace: %[2]s
spec:
  analytics: {sensitivity: high, model: seasonal}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %[3]s
  namespace: %[2]s
spec:
  harness:
    type: Declarative
    systemMessage: "Answer in one word."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %[5]s
  telemetry:
    policyRef: ewma
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %[4]s
  namespace: %[2]s
spec:
  harness:
    type: Declarative
    systemMessage: "Answer in one word."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %[5]s
  telemetry:
    policyRef: seasonal
`, curlPod, testNamespace, ewmaAgent, seasonalAgent, apiKeySecret)
		Eventually(func() error {
			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(manifest)
			_, err := utils.Run(cmd)
			return err
		}, 15*time.Second, time.Second).Should(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
		for _, agent := range []string{ewmaAgent, seasonalAgent} {
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agent, "-o",
					`jsonpath={.status.conditions[?(@.type=="ModelReady")].status}{.status.conditions[?(@.type=="HarnessReady")].status}{.status.conditions[?(@.type=="GatewayReady")].status}`))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(Equal("TrueTrueTrue"))
			}, 180*time.Second, 3*time.Second).Should(Succeed())
			Eventually(func(g Gomega) {
				out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "curl", "-sS", "-m", "30",
					"-X", "POST", fmt.Sprintf("%s/a2a/%s/%s/", gatewayEndpoint, testNamespace, agent), "-H", gatewayAuthHeader(), "-H", "Content-Type: application/json",
					"-d", `{"jsonrpc":"2.0","id":"w","method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":"warm"}],"messageId":"warm"}}}`))
				g.Expect(out).To(ContainSubstring("mockllm-echo"))
			}, 90*time.Second, 5*time.Second).Should(Succeed())
		}

		By("seeding the same week of history for both agents (after the warm-up calls, so the seed is the whole history)")
		clearHistory()
		seedWeek(ewmaAgent)
		seedWeek(seasonalAgent)
		Expect(psql(fmt.Sprintf(`SELECT count(*) FROM usage_events WHERE agent = '%s'`, alias(seasonalAgent)))).NotTo(Equal("0"))
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=true", "--timeout=180s"))
		clearHistory()
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			for _, a := range []string{ewmaAgent, seasonalAgent} {
				_, _ = fmt.Fprintf(GinkgoWriter, "%s anomalies:\n%s\nrecent minutes:\n%s\n", a,
					psql(fmt.Sprintf(`SELECT * FROM agent_anomalies WHERE agent = '%s'`, alias(a))),
					psql(fmt.Sprintf(`SELECT date_trunc('minute', ts), count(*) FROM usage_events WHERE agent = '%s' AND ts > now() - interval '15 minutes' GROUP BY 1 ORDER BY 1`, alias(a))))
			}
		}
	})

	It("treats a routine busy-hour minute as a burst under ewma and as expected under seasonal", func() {
		// Start at the top of a minute so each agent's calls land in one bucket.
		time.Sleep(time.Until(time.Now().Truncate(time.Minute).Add(time.Minute + 2*time.Second)))
		exec_(callScript(ewmaAgent, routineCalls, "routine"))
		exec_(callScript(seasonalAgent, routineCalls, "routine"))

		Eventually(func(g Gomega) {
			g.Expect(anomalyEvents(ewmaAgent)).To(And(ContainSubstring("calls: 10.0 calls"), ContainSubstring("model ewma")))
		}, 4*time.Minute, 10*time.Second).Should(Succeed())
		// The detector has now judged that minute (the two agents reconcile on the same cadence);
		// one more pass for good measure.
		time.Sleep(90 * time.Second)
		Expect(anomalyEvents(seasonalAgent)).To(BeEmpty(), "ten calls at the agent's busy hour are routine to the seasonal model")
		Expect(psql(fmt.Sprintf(`SELECT count(*) FROM agent_anomalies WHERE agent = '%s'`, alias(seasonalAgent)))).To(Equal("0"))
	})

	It("still flags a real burst on the seasonal agent, and the row and Event name the model", func() {
		time.Sleep(time.Until(time.Now().Truncate(time.Minute).Add(time.Minute + 2*time.Second)))
		start := time.Now()
		for w := range burstWaves {
			exec_(callScript(seasonalAgent, burstWaveCalls, fmt.Sprintf("burst%d", w)))
		}
		_, _ = fmt.Fprintf(GinkgoWriter, "burst of %d waves x %d calls took %s\n", burstWaves, burstWaveCalls, time.Since(start).Round(time.Second))
		Expect(time.Since(start)).To(BeNumerically("<", 55*time.Second), "the burst must land inside one minute bucket")

		calls := regexp.MustCompile(`calls: ([0-9.]+) calls in the minute`)
		Eventually(func(g Gomega) {
			events := anomalyEvents(seasonalAgent)
			g.Expect(events).To(ContainSubstring("model seasonal)"))
			m := calls.FindStringSubmatch(events)
			g.Expect(m).To(HaveLen(2), "no calls anomaly yet: %s", events)
			n, err := strconv.ParseFloat(m[1], 64)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(n).To(BeNumerically(">=", burstMinLanded), "the burst that landed: %s", events)
		}, 4*time.Minute, 10*time.Second).Should(Succeed())
		rows := psql(fmt.Sprintf(`SELECT metric, model, round(baseline::numeric, 1) FROM agent_anomalies WHERE agent = '%s' ORDER BY metric`, alias(seasonalAgent)))
		Expect(rows).To(ContainSubstring("calls|seasonal|"))
		// The seasonal baseline for this hour is the seeded twelve a minute (the two quiet hours
		// pull the level down a little), not the quiet hour's one.
		for _, line := range strings.Split(rows, "\n") {
			if strings.HasPrefix(line, "calls|") {
				Expect(line).To(MatchRegexp(`^calls\|seasonal\|(9|1[0-2])\.\d$`), "baseline should be near the seeded busy-hour rate: %s", line)
			}
		}
	})
})
