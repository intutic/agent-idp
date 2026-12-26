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

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/test/utils"
)

// M69: the findings that size what agents run in, on real sandboxes and the metrics of the lane's own
// Prometheus. A warm pool nobody uses is emptied by the operator itself, because its owner asked for
// that; one larger than any burst, an agent that requests far more than it uses, and a sandbox service
// that does, each get the smaller size. Nightly: the windows alone are eight minutes.
var _ = Describe("M69: Efficiency recommendations for sandboxes [nightly] (warm pools, agents and sandbox services larger than their use; an idle warm pool emptied by itself)", Ordered, func() {
	const (
		ns           = "e2e-m69"
		probe        = curlPodNameM15 // gatewayRPC's
		gateway      = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		sizingWindow = 8 * time.Minute
	)
	kubectl := func(g Gomega, args ...string) string {
		out, err := utils.Run(exec.Command("kubectl", append([]string{"-n", ns}, args...)...))
		g.Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	agent := func(name, annotations, sandbox string) string {
		return fmt.Sprintf(`
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %s, namespace: %s, annotations: {%s}}
spec:
  harness: {type: Custom, image: "ghcr.io/intutic/harness-echo:dev", systemMessage: "You wait."}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m69-key}
  guardrails: {dlp: none}
  sandbox: {enabled: true, ttlSeconds: 3600, %s}
`, name, ns, annotations, sandbox)
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "-n", "monitoring", "rollout", "status", "deploy/prometheus-server", "--timeout=180s")); err != nil {
			Skip("the lane has no Prometheus: " + err.Error())
		}
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		})
		enableEfficiencyM68(2*time.Minute, sizingWindow, "EFFICIENCY_APPLY=true")
		applyManifestM19(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m69-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: v1
kind: Pod
metadata: {name: %[2]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"]}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: roomy, namespace: %[1]s}
spec:
  flavor: TrueForge
  trueForge: {tenantName: acme}
  callers: [%[1]s]
  idleTTLSeconds: 3600
  tenantRef: e2e-m69
  resources: {requests: {cpu: 500m, memory: 512Mi}}`, ns, probe) +
			agent("unused", platformv1beta1.AnnotationEfficiency+": "+platformv1beta1.EfficiencyApply, "scope: session, warmReplicas: 1") +
			agent("crowded", "", "scope: session, warmReplicas: 3") +
			agent("greedy", "", "resources: {requests: {cpu: 500m, memory: 512Mi}}"))
		kubectl(Default, "wait", "--for=condition=Ready", "pod/"+probe, "--timeout=120s")
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get",
				"managedagents,sandboxservices,efficiencyreports,agentsessions,sandboxclaims,sandboxwarmpools,pods", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\n", out)
			out, _ = utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deployment/agentidp-controller-manager", "-c", "manager", "--tail=40"))
			_, _ = fmt.Fprintf(GinkgoWriter, "operator log tail:\n%s\n", out)
		}
	})

	// finding waits for a finding of the report called report.
	finding := func(report string, kind platformv1beta1.EfficiencyFindingType) *platformv1beta1.EfficiencyFinding {
		GinkgoHelper()
		var found *platformv1beta1.EfficiencyFinding
		Eventually(func(g Gomega) {
			r := efficiencyReportM68(g, ns, report)
			found = findingM68(r, kind)
			g.Expect(found).NotTo(BeNil(), "%s %+v", evaluatedM68(r), r.Status.Findings)
		}, sizingWindow+8*time.Minute, 10*time.Second).Should(Succeed())
		return found
	}

	It("puts one session on the crowded agent and one sandbox in the service", func() {
		Eventually(func(g Gomega) {
			g.Expect(kubectl(g, "get", "sandboxwarmpool", "crowded-sandbox-pool", "-o", "jsonpath={.status.readyReplicas}")).To(Equal("3"))
		}, 8*time.Minute, 10*time.Second).Should(Succeed())
		// What the harness answers does not matter: the turn claims a warm sandbox.
		body := `{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user","messageId":"m69-1","contextId":"ctx-m69","parts":[{"kind":"text","text":"hello"}]}}}`
		Eventually(func(g Gomega) {
			gatewayRPC(gateway, ns, "crowded", body, false)
			g.Expect(kubectl(g, "get", "agentsessions", "-l", platformv1beta1.LabelAgent+"=crowded", "-o", "name")).NotTo(BeEmpty())
		}, 5*time.Minute, 10*time.Second).Should(Succeed())

		kubectl(Default, "wait", "sandboxservice/roomy", "--for=condition=Ready", "--timeout=300s")
		Eventually(func(g Gomega) {
			g.Expect(kubectl(g, "exec", probe, "--", "curl", "-sS", "-m", "200", "-H", "Content-Type: application/json",
				"-d", `{"sandbox_id":"acme.4f7b5e2a-1c3d-4e5f-8a9b-0c1d2e3f4a69","command":"echo up"}`,
				"http://roomy-sandbox-server."+ns+".svc.cluster.local/exec")).To(ContainSubstring("up"))
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("empties the warm pool nobody used, because its owner asked for that, and records how to undo it", func() {
		Eventually(func(g Gomega) {
			g.Expect(kubectl(g, "get", "managedagent", "unused", "-o", "jsonpath={.spec.sandbox.warmReplicas}")).To(BeElementOf("", "0"))
		}, sizingWindow+8*time.Minute, 10*time.Second).Should(Succeed())
		applied := kubectl(Default, "get", "managedagent", "unused", "-o",
			`jsonpath={.metadata.annotations.platform\.agentidp\.io/efficiency-applied}`)
		Expect(applied).To(ContainSubstring(`"undo":{"spec":{"sandbox":{"warmReplicas":1}}}`))
		Expect(kubectl(Default, "get", "events", "--field-selector", "reason=EfficiencyApplied", "-o", "jsonpath={.items[*].message}")).
			To(ContainSubstring("IdleWarmPool"))
		Eventually(func(g Gomega) {
			g.Expect(kubectl(g, "get", "sandboxwarmpool", "unused-sandbox-pool", "-o", "jsonpath={.spec.replicas}")).To(BeElementOf("", "0"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("sizes the warm pool to the most sandboxes claimed at once", func() {
		Expect(finding("managedagent-crowded", platformv1beta1.FindingOversizedWarmPool).Patch).
			To(MatchJSON(`{"spec":{"sandbox":{"warmReplicas":1}}}`))
		Expect(kubectl(Default, "get", "managedagent", "crowded", "-o", "jsonpath={.spec.sandbox.warmReplicas}")).To(Equal("3"), "a size is left to a person")
	})

	It("finds that the agent and the service request more than they use", func() {
		for report, path := range map[string]string{"managedagent-greedy": `{"spec":{"sandbox":{"resources":{"requests":{`, "sandboxservice-roomy": `{"spec":{"resources":{"requests":{`} {
			found := finding(report, platformv1beta1.FindingOversizedRequests)
			Expect(found.Patch).To(And(HavePrefix(path), ContainSubstring(`"cpu"`), ContainSubstring(`"memory"`)), report)
			_, _ = fmt.Fprintf(GinkgoWriter, "%s: %s %+v\n", report, found.Patch, found.Evidence)
		}
	})
})
