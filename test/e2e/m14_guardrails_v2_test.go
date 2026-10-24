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

// M14's scenario: GuardrailPolicy v2 — the aggregate error-rate circuit breaker, real
// Presidio-delegated PII redaction, the D15 approve-hold tri-state's interim fail-closed
// timeout, and honest UnsupportedField reporting for the one genuinely unenforceable field
// (egress) rather than a silent no-op. Requires guardrails.presidio.enabled=true (real
// Microsoft Presidio analyzer+anonymizer Deployments — see values.yaml's doc) and
// guardrails.nemo.enabled is NOT required here (nemo-shim's own detection is covered by
// unit/envtest, not this live lane, to keep this suite's live-cluster surface bounded).
//
// NOTE on the plan's original "egress allowlist enforced from policy" e2e line: building
// this required discovering, live, that guardian's egress-gateway mode (cmd/guardian
// -mode=egress-gateway) has NEVER been wired to any Deployment or pod-injection path in
// this operator — only sidecar mode is ever launched (see
// internal/controller/guardrail.go's unsupportedFields doc, added this milestone). Rather
// than fabricate enforcement that doesn't exist, GuardrailReconciler now reports
// GuardrailReady=False/UnsupportedField for any policy requesting an egress allowlist —
// this suite asserts THAT honest behavior instead. Real egress enforcement is deferred to
// a future milestone that actually builds the traffic-plane wiring (M15's agentgateway is
// the likely real home for it).
var _ = Describe("M14: guardrails v2 (error-rate breaker, presidio redaction, approve-hold, egress allowlist enforced)", Ordered, func() {
	const (
		testNamespace = "e2e-m14"
		apiKeySecret  = "guardian-key"
		guardianPort  = 4000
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
				"managedagents,guardrailpolicies,pods", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "ManagedAgent/guardrail objects:\n%s\n", out)
		}
	})

	// portForward mirrors m6_guardian_test.go's helper — guardian binds 127.0.0.1 only
	// (fail-closed by construction), so port-forward into the pod is the only way to reach
	// it directly for this suite's assertions.
	portForward := func(podName string) (int, func()) {
		localPort := 25000 + GinkgoParallelProcess()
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

	applyManifest := func(manifest string) {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
	}

	waitReady := func(agentName string) {
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", `jsonpath={.status.phase}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Ready"))
		}, 90*time.Second, 2*time.Second).Should(Succeed())
	}

	It("trips the error-rate circuit breaker on real upstream 5xx and recovers after cooldown", func() {
		agentName := "breaker-errorrate"
		policyName := "errorrate-guardrails"

		By("creating a GuardrailPolicy with a tight error-rate breaker")
		applyManifest(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: %s
  namespace: %s
spec:
  circuitBreaker:
    errorRatePercent: 50
    # windowSeconds is deliberately generous, not tight: LiteLLM's own retry/backoff
    # against an unreachable backend takes ~5s per call (verified live), so driving 10
    # sequential requests to cross the min-samples floor can take close to a minute —
    # a tight window would roll over and reset the tally mid-loop before the trip fires.
    windowSeconds: 300
    cooldownSeconds: 8
    action: block
`, policyName, testNamespace))

		applyManifest(fmt.Sprintf(`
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
`, agentName, testNamespace, apiKeySecret, policyName))

		waitReady(agentName)
		localPort, stop := portForward(agentName + "-sandbox")
		defer stop()

		By("confirming a normal call succeeds before the breaker sees any errors")
		statusCode, _ := chatRequest(localPort, "warm-up call")
		Expect(statusCode).To(Equal(http.StatusOK))

		// Scaling the shared mockllm Deployment to 0 makes LiteLLM's own backend
		// connection fail, which LiteLLM surfaces as a genuine 500 (verified live: a
		// request-not-found/malformed-body request only ever gets LiteLLM's own 400/404
		// validation, never a 5xx — an unreachable backend is the one honest way to
		// produce one). Safe here because Ginkgo runs this package's specs serially by
		// default (see Makefile's e2e-fast/e2e-full targets: no -ginkgo.procs) — no other
		// spec can be mid-flight against mockllm concurrently — and mockllm is always
		// restored via DeferCleanup even if this spec fails partway through.
		By("scaling mockllm to 0 to force real upstream 5xx responses")
		_, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "scale", "deploy", "mockllm", "--replicas=0"))
		Expect(err).NotTo(HaveOccurred())
		_, _ = utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "wait", "--for=delete", "pod",
			"-l", "app=mockllm", "--timeout=30s"))
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "scale", "deploy", "mockllm", "--replicas=1"))
			_, _ = utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "rollout", "status", "deploy", "mockllm", "--timeout=60s"))
		})

		// Drive enough requests against the now-unreachable backend to cross the
		// ErrorRateBreaker's hardcoded min-samples floor (10) at a >=50% error rate — the
		// breaker trips mid-loop once that threshold is crossed, so later calls in this
		// loop legitimately see 429 (refused before ever reaching upstream) instead of
		// a 5xx; this loop only needs to guarantee the floor is crossed, not assert a
		// specific code per call. Which 5xx is the router's to choose (LiteLLM answered an
		// unreachable upstream with 500 up to v1.97 and 502 by v1.104); the breaker counts
		// every status from 500 up.
		By("driving 10 requests against the now-unreachable backend to cross the min-samples floor")
		for range 10 {
			statusCode, _ := chatRequest(localPort, "trip the breaker")
			Expect(statusCode).To(Or(BeNumerically(">=", http.StatusInternalServerError), Equal(http.StatusTooManyRequests)))
		}

		By("confirming the breaker is now tripped: even a request that would otherwise succeed is refused")
		statusCode, respBody := chatRequest(localPort, "should be blocked")
		Expect(statusCode).To(Equal(http.StatusTooManyRequests))
		Expect(respBody).To(ContainSubstring("circuit breaker"))

		By("restoring mockllm and confirming the breaker recovers once the cooldown elapses")
		_, err = utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "scale", "deploy", "mockllm", "--replicas=1"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "rollout", "status", "deploy", "mockllm", "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			statusCode, _ := chatRequest(localPort, "post-cooldown probe")
			g.Expect(statusCode).To(Equal(http.StatusOK))
		}, 20*time.Second, 2*time.Second).Should(Succeed())
	})

	It("redacts PII via a real Presidio analyzer+anonymizer deployment", func() {
		agentName := "presidio-redact"
		policyName := "presidio-guardrails"

		By("creating a GuardrailPolicy delegating PII detection to the in-cluster Presidio deployment")
		applyManifest(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: %s
  namespace: %s
spec:
  # provider: presidio is required for GuardrailReady, not just providerConfig's URLs —
  # GuardrailReconciler's unsupportedFields check ties dlp.pii's validity to this field
  # (see internal/controller/guardrail.go) even though the rendered sidecar is always
  # guardian/intutic regardless of provider (guardian is the one process that ever reads
  # the resolved Config — see pkg/guardrails/presidio's package doc). provider here is a
  # capability declaration/validation signal, not a sidecar selector.
  provider: presidio
  dlp:
    pii: true
    action: redact
  providerConfig:
    presidio.analyzerUrl: "http://presidio-analyzer.agentidp-system.svc.cluster.local:3000"
    presidio.anonymizerUrl: "http://presidio-anonymizer.agentidp-system.svc.cluster.local:3000"
`, policyName, testNamespace))

		applyManifest(fmt.Sprintf(`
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
`, agentName, testNamespace, apiKeySecret, policyName))

		waitReady(agentName)
		localPort, stop := portForward(agentName + "-sandbox")
		defer stop()

		By("confirming an email address is redacted by the real Presidio deployment before reaching the model")
		Eventually(func(g Gomega) {
			statusCode, respBody := chatRequest(localPort, "contact me at jane.doe@example.com about this")
			g.Expect(statusCode).To(Equal(http.StatusOK))
			// mockllm echoes the request content back in its response (see m6's
			// "mockllm-echo: ..." assertion) — asserting the echo marker IS present,
			// alongside the email's absence, rules out a false-positive pass where the
			// request silently failed to reach mockllm at all rather than genuinely being
			// redacted first.
			g.Expect(respBody).To(ContainSubstring("mockllm-echo:"))
			g.Expect(respBody).NotTo(ContainSubstring("jane.doe@example.com"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())
	})

	It("holds an approve-flagged DLP match then times out fail-closed", func() {
		agentName := "approve-hold"
		policyName := "approve-guardrails"

		By("creating a GuardrailPolicy with dlp.action=approve on a secret match")
		applyManifest(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: %s
  namespace: %s
spec:
  dlp:
    secrets: true
    action: approve
`, policyName, testNamespace))

		applyManifest(fmt.Sprintf(`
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
`, agentName, testNamespace, apiKeySecret, policyName))

		waitReady(agentName)
		localPort, stop := portForward(agentName + "-sandbox")
		defer stop()

		By("confirming a secret-matching request is held then resolves to a fail-closed 403 (guardian's default 30s HoldTimeout)")
		start := time.Now()
		statusCode, respBody := chatRequest(localPort, "my key is AKIAIOSFODNN7EXAMPLE")
		elapsed := time.Since(start)

		Expect(statusCode).To(Equal(http.StatusForbidden))
		Expect(respBody).To(ContainSubstring("held for approval"))
		Expect(elapsed).To(BeNumerically(">=", 25*time.Second),
			"expected the request to be held for guardian's ~30s default HoldTimeout before failing closed, got %v", elapsed)
	})

	It("enforces an egress allowlist through the agent's guardian egress gateway: allowlisted host tunnels, any other is refused", func() {
		agentName := "egress-gated"
		policyName := "egress-guardrails"
		const allowedHost = "mockllm.agentidp-system.svc.cluster.local"
		applyManifest(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: %s
  namespace: %s
spec:
  dlp:
    secrets: true
  egress:
    allow: ["%s"]
`, policyName, testNamespace, allowedHost))
		applyManifest(fmt.Sprintf(`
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
  guardrails:
    policyRef: %s
`, agentName, testNamespace, apiKeySecret, policyName))

		By("GuardrailReady becomes True once the sidecar is in and the egress gateway pod is available")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", `jsonpath={.status.conditions[?(@.type=="GuardrailReady")].status}/{.status.conditions[?(@.type=="GuardrailReady")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True/SidecarInjected"))
		}, 3*time.Minute, 3*time.Second).Should(Succeed())

		By("the harness pod is told to use the gateway")
		Eventually(func(g Gomega) {
			// Fully qualified: kagent 1.0 (alpha16) serves a SandboxTemplate kind of its own.
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "sandboxtemplates.extensions.agents.x-k8s.io", agentName+"-sandbox-template", "-o",
				`jsonpath={.spec.podTemplate.spec.containers[0].env[?(@.name=="HTTPS_PROXY")].value}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("http://" + agentName + "-guardian." + testNamespace + ".svc.cluster.local:4001"))
		}, time.Minute, 3*time.Second).Should(Succeed())

		By("a CONNECT tunnel to the allowlisted host is spliced through; one to any other host is refused with 403")
		proxy := "http://" + agentName + "-guardian." + testNamespace + ".svc.cluster.local:4001"
		curlPod := "e2e-m14-egress-curl"
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "run", curlPod, "--image=curlimages/curl:latest",
			"--restart=Never", "--command", "--", "sleep", "600"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "pod", curlPod, "--ignore-not-found", "--wait=false"))
		})
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		tunnel := func(target string) string {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "sh", "-c",
				fmt.Sprintf("curl -sS -o /dev/null -w '%%{http_code}' -m 15 -p -x %s %s || echo ' curl-failed'", proxy, target)))
			return strings.TrimSpace(out)
		}
		Eventually(func(g Gomega) {
			g.Expect(tunnel("http://"+allowedHost+":8000/v1/models")).To(Equal("200"), "the allowlisted host answers through the tunnel")
		}, time.Minute, 3*time.Second).Should(Succeed())
		// curl reports a refused CONNECT on stderr ("CONNECT tunnel failed, response 403") and
		// never gets an HTTP status for the tunnelled request itself.
		Expect(tunnel("http://litellm.agentidp-system.svc.cluster.local:4000/health/readiness")).To(ContainSubstring("response 403"),
			"a host outside the allowlist is refused by the gateway before any byte is relayed")
	})
})
