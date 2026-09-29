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

// M24's gate over the real pipeline: every call goes gateway -> kagent -> LiteLLM (the agent's
// virtual key) -> mockllm, LiteLLM's spans flow through the OTel collector into usage_events,
// and the operator's detector reads them back. A soak of ordinary traffic must raise nothing;
// a scripted burst must raise AnomalyDetected and the agent's AgentCard risk.
//
// Slow by nature (~12 minutes): a baseline needs five active minutes before anything is judged.
var _ = Describe("M24: analytics (scripted anomalous burst flips AgentCard risk + emits AnomalyDetected; normal-traffic soak window stays quiet)", Ordered, func() {
	const (
		testNamespace   = "e2e-m24"
		agentName       = "steady"
		apiKeySecret    = "steady-key"
		curlPod         = "e2e-m24-curl"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		soakMinutes     = 7
		callsPerMinute  = 2
		burstCalls      = 30
	)
	agentURL := fmt.Sprintf("%s/a2a/%s/%s/", gatewayEndpoint, testNamespace, agentName)
	// callScript sends n concurrent message/send calls; body text varies per call.
	callScript := func(n int, tag string) string {
		return fmt.Sprintf(`for i in $(seq %d); do curl -sS -m 60 -o /dev/null -X POST %s `+gatewayAuthShell()+` -H 'Content-Type: application/json' `+
			`-d "{\"jsonrpc\":\"2.0\",\"id\":\"$i\",\"method\":\"message/send\",\"params\":{\"message\":{\"role\":\"user\",`+
			`\"parts\":[{\"kind\":\"text\",\"text\":\"%s-$i\"}],\"messageId\":\"%s-$i-$(date +%%s)\"}}}" & done; wait`,
			n, agentURL, tag, tag)
	}
	anomalyEvents := func() string {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "events",
			"--field-selector", "reason=AnomalyDetected,involvedObject.name="+agentName, "-o", "jsonpath={range .items[*]}{.message}{\"\\n\"}{end}"))
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	exec_ := func(script string) {
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "sh", "-c", script))
		Expect(err).NotTo(HaveOccurred())
	}

	// Metering and anomalies are keyed by the agent's namespace/name alias, so a rerun would
	// otherwise inherit the previous run's burst (found running the suite twice in a day: the
	// soak failed because the AgentCard still counted the earlier run's burst as a last-24h anomaly).
	clearAgentHistory := func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deployment/usage-postgres", "--",
			"psql", "-U", "usage", "-d", "usage", "-v", "ON_ERROR_STOP=1", "-c", fmt.Sprintf(
				`DELETE FROM usage_events WHERE agent = 'ma-%[1]s-%[2]s'; DELETE FROM agent_anomalies WHERE agent = 'ma-%[1]s-%[2]s';`,
				testNamespace, agentName)))
		Expect(err).NotTo(HaveOccurred())
	}

	BeforeAll(func() {
		clearAgentHistory()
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
    apiKeySecret: %[4]s
`, curlPod, testNamespace, agentName, apiKeySecret)
		Eventually(func() error {
			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(manifest)
			_, err := utils.Run(cmd)
			return err
		}, 15*time.Second, time.Second).Should(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={.status.conditions[?(@.type=="ModelReady")].status}{.status.conditions[?(@.type=="HarnessReady")].status}{.status.conditions[?(@.type=="GatewayReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("TrueTrueTrue"))
		}, 180*time.Second, 3*time.Second).Should(Succeed())
		// The first call after readiness can race the gateway's xDS push.
		Eventually(func(g Gomega) {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "curl", "-sS", "-m", "30",
				"-X", "POST", agentURL, "-H", gatewayAuthHeader(), "-H", "Content-Type: application/json",
				"-d", `{"jsonrpc":"2.0","id":"w","method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":"warm"}],"messageId":"warm"}}}`))
			g.Expect(out).To(ContainSubstring("mockllm-echo"))
		}, 90*time.Second, 5*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=true", "--timeout=180s"))
		clearAgentHistory()
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deployment/usage-postgres", "--",
				"psql", "-U", "usage", "-d", "usage", "-c", fmt.Sprintf(
					`SELECT date_trunc('minute', ts) m, count(*) FROM usage_events WHERE agent = 'ma-%s-%s' AND meter = 'tokens_in' GROUP BY m ORDER BY m;`,
					testNamespace, agentName)))
			anomalies, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deployment/usage-postgres", "--",
				"psql", "-U", "usage", "-d", "usage", "-c", fmt.Sprintf(`SELECT * FROM agent_anomalies WHERE agent = 'ma-%s-%s';`, testNamespace, agentName)))
			_, _ = fmt.Fprintf(GinkgoWriter, "per-minute calls:\n%s\nanomalies:\n%s\n", out, anomalies)
		}
	})

	It("stays quiet through a soak of ordinary traffic", func() {
		for m := 0; m < soakMinutes; m++ {
			start := time.Now()
			exec_(callScript(callsPerMinute, fmt.Sprintf("soak%d", m)))
			time.Sleep(time.Minute - time.Since(start))
		}
		// Give the detector two passes over the last soak minutes.
		time.Sleep(90 * time.Second)
		Expect(anomalyEvents()).To(BeEmpty(), "ordinary traffic must not raise AnomalyDetected")
		risk, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentcard", agentName, "-o", "jsonpath={.status.riskFactors}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(risk).NotTo(ContainSubstring("behavioral anomalies"))
	})

	It("raises AnomalyDetected and the AgentCard risk on a scripted burst", func() {
		// Start the burst at the top of a minute so it lands in one bucket.
		time.Sleep(time.Until(time.Now().Truncate(time.Minute).Add(time.Minute + 2*time.Second)))
		exec_(callScript(burstCalls, "burst"))

		Eventually(func(g Gomega) {
			g.Expect(anomalyEvents()).To(ContainSubstring("calls:"))
		}, 4*time.Minute, 10*time.Second).Should(Succeed())
		_, _ = fmt.Fprintf(GinkgoWriter, "AnomalyDetected events:\n%s\n", anomalyEvents())

		Eventually(func(g Gomega) {
			risk, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentcard", agentName, "-o", "jsonpath={.status.riskFactors}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(risk).To(ContainSubstring("behavioral anomalies in the last 24h (+20)"))
		}, 3*time.Minute, 10*time.Second).Should(Succeed())
	})
})
