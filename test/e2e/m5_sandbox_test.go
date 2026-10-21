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

	"github.com/intutic/agent-idp/test/utils"
)

// M5's scenario: a Custom harness with sandbox.enabled=true and no named warm pool, driving
// SandboxReconciler's auto-created-per-agent-pool path (SandboxTemplate + zero-replica
// SandboxWarmPool + SandboxClaim, all owned by the ManagedAgent) end to end — verified live
// against a real kind cluster (agent-sandbox v0.5.5, Aug 2026) while building this adapter.
// Deliberately does NOT exercise the shared "pool-standard" warm-claim path: that pool is
// namespace-scoped to "default" (see charts/agent-idp/templates/sandboxpool/pool-standard.yaml) and
// this suite, like M4's, runs in its own throwaway namespace — the auto-created path is
// self-contained in any namespace and is the one this operator's own Go code fully owns.
//
// Also confirms KagentHarnessReconciler's sandbox.enabled check (internal/controller/
// harness_kagent.go): a real bug found live during this milestone where a Custom harness
// with sandbox.enabled=true got BOTH a kagent BYO Deployment AND a Sandbox pod created for
// it, each racing to overwrite ma.Status.Endpoint — this suite's HarnessReady assertion
// pins the fix (SandboxOwnsHarness, no kagent Agent at all).
//
// Assumes hack/kind/bootstrap.sh already stood up the cluster (agent-sandbox CRDs +
// controller, our operator, harness-echo image loaded) — see m4_kagent_test.go's doc for
// why this suite skips the shared BeforeSuite's manager rebuild/reload.
var _ = Describe("M5: sandbox adapter (ManagedAgent -> agent-sandbox SandboxClaim -> harness pod)", Ordered, func() {
	const (
		testNamespace = "e2e-m5"
		agentName     = "sandboxed-agent"
		apiKeySecret  = "sandbox-key"
	)

	BeforeAll(func() {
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
				"managedagents,sandboxclaims,sandboxtemplates,sandboxwarmpools,networkpolicies", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "ManagedAgent/sandbox objects:\n%s\n", out)
		}
	})

	It("auto-creates a per-agent sandbox pool, reaches SandboxReady, and is reachable through its NetworkPolicy", func() {
		By("applying the ManagedAgent")
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: Custom
    image: ghcr.io/intutic/harness-echo:dev
    systemMessage: "e2e-m5 sandboxed agent"
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  sandbox:
    enabled: true
    ttlSeconds: 300
`, agentName, testNamespace, apiKeySecret)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("confirming HarnessReady defers entirely to the sandbox (no kagent Agent created)")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", `jsonpath={.status.conditions[?(@.type=="HarnessReady")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("SandboxOwnsHarness"))
		}, 30*time.Second, time.Second).Should(Succeed())
		kagentKind := "agenttemplates.api.kagent.dev"
		if kagentIsV1alpha2() {
			kagentKind = "agents.kagent.dev"
		}
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kagentKind,
			"--no-headers", "--ignore-not-found"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(BeEmpty(), "no kagent object should exist for a sandboxed harness")

		By("waiting for the auto-created SandboxTemplate/SandboxWarmPool/SandboxClaim")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"sandboxtemplates.extensions.agents.x-k8s.io,sandboxwarmpools.extensions.agents.x-k8s.io,"+
					"sandboxclaims.extensions.agents.x-k8s.io", "--no-headers"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring(agentName + "-sandbox-template"))
			g.Expect(out).To(ContainSubstring(agentName + "-sandbox-pool"))
			g.Expect(out).To(ContainSubstring(agentName + "-sandbox"))
		}, 30*time.Second, time.Second).Should(Succeed())

		By("waiting for SandboxReady, GatewayReady, and a resolved endpoint")
		// Waits on GatewayReady too, not just SandboxReady: M15/D14 made ma.Status.Endpoint
		// always resolve to the gateway URL (GatewayReconciler runs after facetSandbox in
		// reconcileOrder and overwrites it — see internal/controller/gateway_agentgateway.go's
		// doc), superseding this suite's original pre-M15 assertion against the sandbox's own
		// direct Service+"/v1/tasks" address. Waiting on both conditions avoids asserting
		// against a transient value from the instant between the two facets converging.
		var endpoint string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", `jsonpath={.status.conditions[?(@.type=="SandboxReady")].status}{"\n"}`+
					`{.status.conditions[?(@.type=="GatewayReady")].status}{"\n"}{.status.endpoint}`))
			g.Expect(err).NotTo(HaveOccurred())
			lines := strings.SplitN(out, "\n", 3)
			g.Expect(lines[0]).To(Equal("True"))
			g.Expect(lines[1]).To(Equal("True"))
			g.Expect(lines[2]).NotTo(BeEmpty())
			endpoint = lines[2]
		}, 90*time.Second, 2*time.Second).Should(Succeed())
		Expect(endpoint).To(Equal(fmt.Sprintf(
			"http://agentidp-gateway.agentidp-system.svc.cluster.local/a2a/%s/%s/", testNamespace, agentName)))

		By("running the harness in gVisor where RuntimeClass gvisor is real (kind: runsc on every node)")
		handler, err := utils.Run(exec.Command("kubectl", "get", "runtimeclass", "gvisor", "-o", "jsonpath={.handler}"))
		Expect(err).NotTo(HaveOccurred())
		if strings.TrimSpace(handler) == "runsc" {
			pod := agentName + "-sandbox"
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pod", pod, "-o", "jsonpath={.spec.runtimeClassName}/{.spec.nodeName}"))
			Expect(err).NotTo(HaveOccurred())
			class, node, _ := strings.Cut(strings.TrimSpace(out), "/")
			Expect(class).To(Equal("gvisor"))
			// What containerd started the pod's sandbox with, read on its node.
			pods, err := utils.Run(exec.Command("docker", "exec", node, "crictl", "pods", "--namespace", testNamespace, "--name", "^"+pod+"$", "-o", "json"))
			Expect(err).NotTo(HaveOccurred())
			var listed struct {
				Items []struct {
					RuntimeHandler string `json:"runtimeHandler"`
				} `json:"items"`
			}
			Expect(json.Unmarshal([]byte(pods), &listed)).To(Succeed())
			Expect(listed.Items).NotTo(BeEmpty(), pods)
			Expect(listed.Items[0].RuntimeHandler).To(Equal("runsc"), "the sandbox pod runs in gVisor, not runc")
		}

		By("reaching the sandboxed harness's /healthz through its own NetworkPolicy's same-namespace ingress pinhole")
		// Deliberately not "kubectl run --rm -i": curl against a healthy in-cluster Service
		// returns near-instantly, and kubectl's exec-attach races the container's own
		// start/exit in that window ("couldn't attach ... falling back to streaming logs"),
		// intermittently losing the output entirely (found live while building this test).
		// Creating the pod, reading its logs once Succeeded, then deleting it separately
		// sidesteps the race — the same pattern used to manually verify this path live.
		healthzURL := fmt.Sprintf("http://%s-sandbox.%s.svc.cluster.local:8080/healthz", agentName, testNamespace)
		_, err = utils.Run(exec.Command("kubectl", "run", "e2e-m5-curl", "-n", testNamespace,
			"--image=curlimages/curl:latest", "--restart=Never", "--command", "--",
			"curl", "-sS", "-m", "5", healthzURL))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "pod", "e2e-m5-curl", "--ignore-not-found"))
		})
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "logs", "e2e-m5-curl"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("ok"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())
	})
})
