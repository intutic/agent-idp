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
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M6's scenario: the guardian sidecar shim (Intutic contract) injected into a sandboxed
// harness's auto-created per-agent pod — verified live against a real kind cluster (Aug
// 2026) while building this adapter. This suite pins two real bugs found only by running
// against the live cluster (neither caught by unit tests):
//
//  1. RBAC: SandboxReconciler's reconcileGuardian applies a per-agent guardian.yaml
//     ConfigMap into the ManagedAgent's own namespace, but the manager ClusterRole had no
//     configmaps rule at all — every guardian-enabled sandboxed agent failed with
//     "configmaps ... is forbidden". Fixed by adding the RBAC marker to
//     internal/controller/sandbox_agentsandbox.go.
//  2. Double "/v1" prefix: guardian.Proxy.forward preserves the incoming request path
//     verbatim, and the harness already sends "/v1/chat/completions" (its configured base
//     is "http://localhost:4000/v1"). reconcileGuardian was passing SandboxReconciler's
//     LiteLLMBaseURL — which carries its OWN "/v1" suffix for the unrelated
//     KagentModelReconciler/kagent-ModelConfig.baseUrl join-based convention — straight
//     through as guardian's UpstreamBaseURL, doubling the prefix and 404ing every real
//     request against LiteLLM. Fixed by stripping that suffix before it reaches guardian.
//     proxy_test.go never caught this because it always exercises NewProxy against a bare
//     httptest.Server origin with no path suffix.
//
// It also pins a deliberate scope boundary: GuardrailReconciler only reports GuardrailReady
// True (guardian actually enforcing) for the auto-pool path this operator builds itself —
// not for a sandboxed agent claiming from a shared, pre-provisioned SandboxWarmPool (that
// pool's podTemplate is fixed; there is no per-agent injection point). See guardrail.go's
// doc for the full rationale.
//
// Assumes hack/kind/bootstrap.sh already stood up the cluster (agent-sandbox, LiteLLM +
// its Postgres, our operator with LITELLM_BASE_URL/LITELLM_MASTER_KEY/GUARDIAN_IMAGE set,
// harness-echo and guardian images loaded) — see e2e_suite_test.go's BeforeSuite for why this suite
// skips the shared BeforeSuite's manager rebuild/reload.
var _ = Describe("M6: guardian shim (ManagedAgent -> sandboxed pod -> injected guardian sidecar)", Ordered, func() {
	const (
		testNamespace  = "e2e-m6"
		apiKeySecret   = "guardian-key"
		policyName     = "default-guardrails"
		killPolicyName = "kill-guardrails"
		guardianPort   = 4000
	)

	BeforeAll(func() {
		By("creating the test namespace")
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")

		By("creating a dummy provider API key secret (mockllm never validates it)")
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", apiKeySecret,
			"-n", testNamespace, "--from-literal=api-key=sk-dummy-mockllm-not-real"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"managedagents,guardrailpolicies,configmaps", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "ManagedAgent/guardrail objects:\n%s\n", out)
		}
	})

	// portForward starts "kubectl port-forward" to podName:guardianPort on an ephemeral
	// local port and returns that port plus a stop func. Guardian binds 127.0.0.1:4000
	// only (fail-closed by construction — see intuticshim.Proxy's doc), so it has no
	// Service; port-forward tunnels directly into the pod's network namespace, which
	// guardian's loopback bind is reachable from regardless of which container asks.
	portForward := func(podName string) (int, func()) {
		localPort := 24000 + GinkgoParallelProcess()
		cmd := exec.Command("kubectl", "-n", testNamespace, "port-forward", "pod/"+podName,
			fmt.Sprintf("%d:%d", localPort, guardianPort))
		Expect(cmd.Start()).To(Succeed())
		Eventually(func() error {
			conn, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", localPort))
			if err == nil {
				_ = conn.Body.Close()
			}
			return err
		}, 15*time.Second, 500*time.Millisecond).Should(Succeed())
		return localPort, func() {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}

	chatRequest := func(localPort int, content string) (int, string) {
		body, _ := json.Marshal(map[string]any{
			"model":    "mockllm",
			"messages": []map[string]string{{"role": "user", "content": content}},
		})
		req, err := http.NewRequest(http.MethodPost,
			fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", localPort), bytes.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer placeholder-not-real")
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		out, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return resp.StatusCode, string(out)
	}

	It("injects guardian into the auto-pool path, redacts secrets, and enforces the fail-closed credential swap", func() {
		agentName := "guardian-dlp"

		By("creating the GuardrailPolicy")
		gpManifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: %s
  namespace: %s
spec:
  dlp:
    secrets: true
    action: redact
  loopBurn:
    maxToolCallsPerMin: 30
    action: kill
`, policyName, testNamespace)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(gpManifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("applying the sandboxed, guardrail-enabled ManagedAgent (Custom harness forces the auto-pool path)")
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
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  sandbox:
    enabled: true
    # runc, not gVisor: this spec reaches guardian (bound to the pod's loopback) with kubectl
    # port-forward, which cannot enter a gVisor sandbox's network stack (it lives in runsc, not
    # in the pod's network namespace). Guardian's own behavior is the same under either runtime.
    runtime: runc
  guardrails:
    policyRef: %s
`, agentName, testNamespace, apiKeySecret, policyName)
		cmd = exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("waiting for Ready with GuardrailReady=True/PolicyResolved (proves the RBAC fix: this used to fail SandboxReady)")
		jsonPath := `jsonpath={.status.phase}{"\n"}` +
			`{.status.conditions[?(@.type=="GuardrailReady")].reason}`
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", jsonPath))
			g.Expect(err).NotTo(HaveOccurred())
			lines := strings.SplitN(out, "\n", 2)
			g.Expect(lines[0]).To(Equal("Ready"))
			g.Expect(lines[1]).To(Equal("SidecarInjected"))
		}, 90*time.Second, 2*time.Second).Should(Succeed())

		By("confirming the pod has both the harness and the injected guardian container")
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pod", agentName+"-sandbox",
			"-o", `jsonpath={.spec.containers[*].name}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Fields(out)).To(ConsistOf("harness", "guardian"))

		localPort, stop := portForward(agentName + "-sandbox")
		defer stop()

		By("round-tripping a normal chat request through guardian -> LiteLLM -> mockllm (pins the double-/v1 fix)")
		statusCode, respBody := chatRequest(localPort, "hello through guardian")
		Expect(statusCode).To(Equal(http.StatusOK))
		Expect(respBody).To(ContainSubstring("mockllm-echo: hello through guardian"))

		By("confirming a secret in the request body is redacted before reaching the model, not blocked outright")
		statusCode, respBody = chatRequest(localPort, "my key is AKIAIOSFODNN7EXAMPLE")
		Expect(statusCode).To(Equal(http.StatusOK))
		Expect(respBody).To(ContainSubstring("[REDACTED"))
		Expect(respBody).NotTo(ContainSubstring("AKIAIOSFODNN7EXAMPLE"))

		By("confirming the harness's placeholder credential is rejected by LiteLLM directly (fail-closed: no bypass)")
		litellmURL := "http://litellm.agentidp-system.svc.cluster.local:4000/v1/chat/completions"
		script := fmt.Sprintf(`curl -sS -o /dev/null -w '%%{http_code}' -X POST %s `+
			`-H "Content-Type: application/json" -H "Authorization: Bearer placeholder-not-real" `+
			`-d '{"model":"mockllm","messages":[{"role":"user","content":"bypass-attempt"}]}'`, litellmURL)
		out, err = utils.Run(exec.Command("kubectl", "run", "e2e-m6-bypass", "-n", testNamespace,
			"--image=curlimages/curl:latest", "--restart=Never", "--command", "--", "sh", "-c", script))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "pod",
				"e2e-m6-bypass", "--ignore-not-found"))
		})
		Eventually(func(g Gomega) {
			logs, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "logs", "e2e-m6-bypass"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(logs).To(ContainSubstring("401"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())
		_ = out
	})

	It("latches KILL permanently once the loop-burn circuit breaker trips", func() {
		agentName := "guardian-killswitch"

		By("creating a tight loop-burn GuardrailPolicy (1 call/min, action=kill)")
		gpManifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: %s
  namespace: %s
spec:
  loopBurn:
    maxToolCallsPerMin: 1
    action: kill
`, killPolicyName, testNamespace)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(gpManifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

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
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  sandbox:
    enabled: true
    # runc, not gVisor: this spec reaches guardian (bound to the pod's loopback) with kubectl
    # port-forward, which cannot enter a gVisor sandbox's network stack (it lives in runsc, not
    # in the pod's network namespace). Guardian's own behavior is the same under either runtime.
    runtime: runc
  guardrails:
    policyRef: %s
`, agentName, testNamespace, apiKeySecret, killPolicyName)
		cmd = exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", `jsonpath={.status.phase}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Ready"))
		}, 90*time.Second, 2*time.Second).Should(Succeed())

		localPort, stop := portForward(agentName + "-sandbox")
		defer stop()

		By("the first call within the window succeeds")
		statusCode, _ := chatRequest(localPort, "first call")
		Expect(statusCode).To(Equal(http.StatusOK))

		// 403, not 429, since b9f9369: a killed session never recovers, and clients retry a 429.
		By("the second call trips the breaker (403)")
		statusCode, respBody := chatRequest(localPort, "second call")
		Expect(statusCode).To(Equal(http.StatusForbidden))
		Expect(respBody).To(ContainSubstring("circuit breaker"))

		By("a later call is still refused: kill latches permanently, it does not reset on the next window/call")
		statusCode, _ = chatRequest(localPort, "third call")
		Expect(statusCode).To(Equal(http.StatusForbidden))
	})

	It("refuses guardrails on the shared warm pool at admission (its fixed template carries no guardian)", func() {
		agentName := "guardian-sharedpool"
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
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  sandbox:
    enabled: true
    warmPool: pool-standard
  guardrails:
    policyRef: %s
`, agentName, testNamespace, apiKeySecret, policyName)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		out, err := utils.Run(cmd)
		Expect(err).To(HaveOccurred(), "a shared pool with guardrails must be denied, not admitted unguarded: %s", out)
		Expect(out).To(ContainSubstring("cannot carry guardrails"))

		By("confirming no guardian container is in the shared pool's pod either way")
		pods, err := utils.Run(exec.Command("kubectl", "-n", "default", "get", "pods",
			"-l", "app.kubernetes.io/warm-pool=pool-standard", "--no-headers", "--ignore-not-found"))
		if err == nil && strings.TrimSpace(pods) != "" {
			podName := strings.Fields(strings.Split(pods, "\n")[0])[0]
			containers, cerr := utils.Run(exec.Command("kubectl", "-n", "default", "get", "pod", podName,
				"-o", `jsonpath={.spec.containers[*].name}`))
			if cerr == nil {
				Expect(strings.Fields(containers)).NotTo(ContainElement("guardian"))
			}
		}
	})
})
