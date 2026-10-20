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

// M18's milestone-closing scenario (D15): guardian's own durable-approval path (M18.6) —
// a HOLD verdict (GuardrailPolicy dlp.action=approve) creates a real ApprovalRequest and
// BLOCKS the original HTTP call while polling it, rather than the M14 interim behavior of
// unconditionally sleeping out HoldTimeout. This suite hits guardian directly (port-forward
// to the sandboxed pod's own Service, exactly like m14_guardrails_v2_test.go's own
// portForward/chatRequest helpers — duplicated here per this package's established
// per-file-closure convention, not shared, since Ginkgo closures can't cross Describe
// blocks) rather than through the gateway, since guardian's BLOCKING behavior (the thing
// this milestone actually added) is what needs proving — the gateway ext-proc hook's own,
// deliberately NON-blocking hold path (M18.7) was already live-verified manually during
// this milestone's own development and is covered by pkg/gatewayextproc's unit tests
// (TestServer_ResolveHold_*), not re-proven here.
//
// m14_guardrails_v2_test.go's own "holds an approve-flagged DLP match then times out
// fail-closed" spec is UNCHANGED by M18 and still passes: that test's namespace has no
// ApprovalPolicy at all, so the operator's /v1/approvals POST 404s ("no ApprovalPolicy
// matches"), and guardian correctly falls back to the exact same pre-M18 interim behavior
// that test asserts — proving the fallback path, not the durable one this suite covers.
//
// Assumes hack/kind/bootstrap.sh has already stood up the full dev cluster.
var _ = Describe("M18: approvals (guardian hold -> ApprovalRequest -> RBAC-gated approval resumes the call; deny blocks; expiry fails closed; impersonation rejected)", Ordered, func() {
	const (
		testNamespace = "e2e-m18"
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

		By("creating the GuardrailPolicy every agent below shares (dlp.action=approve on a secret match)")
		applyManifestM18(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: approve-guardrails
  namespace: %s
spec:
  dlp:
    secrets: true
    action: approve
`, testNamespace))
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"managedagents,guardrailpolicies,approvalpolicies,approvalrequests", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M18 objects:\n%s\n", out)
		}
	})

	portForward := func(podName string) (int, func()) {
		localPort := 25100 + GinkgoParallelProcess()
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

	waitReady := func(agentName string) {
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", `jsonpath={.status.conditions[?(@.type=="HarnessReady")].status}{"\n"}{.status.conditions[?(@.type=="SandboxReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True\nTrue"))
		}, 90*time.Second, 2*time.Second).Should(Succeed())
	}

	// chatResult carries a background chatRequest call's outcome back to the spec via a
	// channel — guardian genuinely blocks the HTTP connection while a hold is unresolved,
	// so proving "an approval resumes the SAME held call" needs the request in flight
	// concurrently with the kubectl approve below, not issued after the fact.
	type chatResult struct {
		status int
		body   string
	}
	sendInBackground := func(localPort int, content string) <-chan chatResult {
		ch := make(chan chatResult, 1)
		go func() {
			defer GinkgoRecover()
			status, body := chatRequest(localPort, content)
			ch <- chatResult{status, body}
		}()
		return ch
	}

	// waitForOneApprovalRequest returns the single ApprovalRequest owned by agentName —
	// guardian's own tryDurableHold creates at most one per (agentRef, rule) signature, and
	// each spec below uses a distinct agent/rule pair, so "exactly one" also catches an
	// accidental double-create.
	waitForOneApprovalRequest := func(agentName string) string {
		var name string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "approvalrequest",
				"-o", fmt.Sprintf(`jsonpath={range .items[?(@.spec.agentRef=="%s")]}{.metadata.name}{"\n"}{end}`, agentName)))
			g.Expect(err).NotTo(HaveOccurred())
			names := strings.Fields(out)
			g.Expect(names).To(HaveLen(1), "want exactly one ApprovalRequest for agent %s, out=%q", agentName, out)
			name = names[0]
		}, 30*time.Second, 2*time.Second).Should(Succeed())
		return name
	}

	approve := func(name, by string) {
		patch := fmt.Sprintf(`[{"op":"add","path":"/status/decisions","value":[{"by":%q,"verdict":"Approve","decidedAt":"%s"}]}]`,
			by, time.Now().UTC().Format(time.RFC3339))
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "approvalrequest", name,
			"--subresource=status", "--type=json", "--patch", patch))
		Expect(err).NotTo(HaveOccurred())
	}

	deny := func(name, by string) {
		patch := fmt.Sprintf(`[{"op":"add","path":"/status/decisions","value":[{"by":%q,"verdict":"Deny","decidedAt":"%s"}]}]`,
			by, time.Now().UTC().Format(time.RFC3339))
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "approvalrequest", name,
			"--subresource=status", "--type=json", "--patch", patch))
		Expect(err).NotTo(HaveOccurred())
	}

	newAgent := func(agentName, guardrailPolicy string) {
		applyManifestM18(fmt.Sprintf(`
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
`, agentName, testNamespace, apiKeySecret, guardrailPolicy))
		waitReady(agentName)
	}

	It("holds a secret-matching request, and an RBAC-gated kubectl approval resumes it", func() {
		agentName := "approve-resume"
		applyManifestM18(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalPolicy
metadata:
  name: %s-policy
  namespace: %s
spec:
  match:
    riskClasses: ["dlp.aws-access-key-id"]
  minApprovals: 1
  ttlSeconds: 120
`, agentName, testNamespace))
		newAgent(agentName, "approve-guardrails")

		localPort, stop := portForward(agentName + "-sandbox")
		defer stop()

		By("sending a secret-matching request in the background — guardian blocks the connection while held")
		resultCh := sendInBackground(localPort, "my key is AKIAIOSFODNN7EXAMPLE")

		By("confirming a real, durable ApprovalRequest was created for this hold")
		name := waitForOneApprovalRequest(agentName)
		got, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "approvalrequest", name,
			"-o", `jsonpath={.status.phase}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("Pending"))

		By("approving it via an RBAC-gated kubectl patch")
		approve(name, "kubernetes-admin")

		By("confirming the ORIGINAL blocked call resumes and succeeds — not a retry, the same held connection")
		Eventually(resultCh, 15*time.Second).Should(Receive(WithTransform(func(r chatResult) int { return r.status }, Equal(http.StatusOK))))
	})

	It("denies a held request, blocking it (HIJACK-equivalent)", func() {
		agentName := "approve-deny"
		applyManifestM18(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalPolicy
metadata:
  name: %s-policy
  namespace: %s
spec:
  match:
    riskClasses: ["dlp.github-token"]
  minApprovals: 1
  ttlSeconds: 120
`, agentName, testNamespace))
		newAgent(agentName, "approve-guardrails")

		localPort, stop := portForward(agentName + "-sandbox")
		defer stop()

		// A DIFFERENT secret pattern than every other spec in this suite (a GitHub token,
		// not an AWS key) — found live building this suite: every spec sharing the same
		// riskClasses match makes ApprovalsAPIServer.resolvePolicy's own documented
		// "first match by NAME, no specificity resolution" tie-break pick whichever
		// spec's policy happens to sort first alphabetically, resolving THIS spec's hold
		// against a DIFFERENT spec's policy (wrong minApprovals/ttlSeconds) — a real bug in
		// this test, not in resolvePolicy itself, caught by the "expires ~5s, not ~120s"
		// assertion in the next spec failing outright.
		resultCh := sendInBackground(localPort, "token is ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789AB")
		name := waitForOneApprovalRequest(agentName)

		By("denying it")
		deny(name, "kubernetes-admin")

		By("confirming the blocked call resolves to 403, not 200")
		Eventually(resultCh, 15*time.Second).Should(Receive(WithTransform(func(r chatResult) int { return r.status }, Equal(http.StatusForbidden))))
	})

	It("fails closed when an ApprovalRequest expires before any decision", func() {
		agentName := "approve-expire"
		applyManifestM18(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalPolicy
metadata:
  name: %s-policy
  namespace: %s
spec:
  match:
    riskClasses: ["dlp.gitlab-token"]
  minApprovals: 1
  ttlSeconds: 5
`, agentName, testNamespace))
		newAgent(agentName, "approve-guardrails")

		localPort, stop := portForward(agentName + "-sandbox")
		defer stop()

		start := time.Now()
		resultCh := sendInBackground(localPort, "token is glpat-ABCDEFGHIJKLMNOPQRST")
		waitForOneApprovalRequest(agentName)

		By("leaving it undecided and confirming it resolves to 403 near the policy's 5s TTL, well under guardian's own 30s cap")
		var result chatResult
		Eventually(resultCh, 25*time.Second).Should(Receive(&result))
		elapsed := time.Since(start)

		Expect(result.status).To(Equal(http.StatusForbidden))
		Expect(elapsed).To(BeNumerically("<", 20*time.Second),
			"expected the durable expiry (~5s TTL) to resolve this well before guardian's own 30s interim-fallback timeout, got %v", elapsed)
	})

	It("rejects an impersonated approval decision", func() {
		agentName := "approve-impersonate"
		applyManifestM18(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalPolicy
metadata:
  name: %s-policy
  namespace: %s
spec:
  match:
    riskClasses: ["dlp.slack-token"]
  minApprovals: 1
  ttlSeconds: 120
`, agentName, testNamespace))
		newAgent(agentName, "approve-guardrails")

		localPort, stop := portForward(agentName + "-sandbox")
		defer stop()

		resultCh := sendInBackground(localPort, "token is xoxb-1234567890-ABCDEFGHIJ")
		name := waitForOneApprovalRequest(agentName)

		By("attempting to approve as kubernetes-admin while claiming to BE a different user")
		patch := `[{"op":"add","path":"/status/decisions","value":[{"by":"someone-else","verdict":"Approve","decidedAt":"2026-01-01T00:00:00Z"}]}]`
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "approvalrequest", name,
			"--subresource=status", "--type=json", "--patch", patch))
		Expect(err).To(HaveOccurred(), "expected the status-subresource webhook to reject an impersonated decision, got: %s", out)
		Expect(out).To(ContainSubstring("must match the authenticated user"))

		By("confirming the real approval, as the real authenticated user, still resumes the call")
		approve(name, "kubernetes-admin")
		Eventually(resultCh, 15*time.Second).Should(Receive(WithTransform(func(r chatResult) int { return r.status }, Equal(http.StatusOK))))
	})
})

func applyManifestM18(manifest string) {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	Expect(err).NotTo(HaveOccurred())
}
