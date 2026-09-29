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

// M19's milestone-closing scenario: a two-agent AgentWorkflow (plan -> execute) compiled to
// a real inline Argo Workflow, driven end to end by cmd/a2acaller pods through the shared
// gateway, with an approvalGate on the second step. Two properties this suite proves that
// unit/envtest coverage structurally cannot (pkg/agentworkflow's own golden-file tests never
// submit to a real Argo controller; internal/controller's own envtest suite fakes every
// Argo node transition by hand — see agentworkflow_controller_test.go's own doc):
//
//  1. The whole chain survives the operator being killed while a step is genuinely suspended
//     awaiting approval — AgentWorkflowReconciler keeps NO in-memory state the CRs/Argo's own
//     status don't already carry, so a restarted operator picks up exactly where it left off
//     (the M11 chaos-drill pattern, reused here against a live approval gate instead of a
//     plain Tenant sync).
//  2. cmd/a2acaller's own idempotency contract (deterministic contextId/messageId per
//     pkg/agentworkflow.TaskID) means a step "retried" with the identical identity — the
//     exact thing Argo's own retryStrategy would produce on a real pod failure — reuses the
//     SAME AgentSession rather than minting a second one, matching the M9/M16 metering
//     pipeline's own per-session attribution.
//
// Assumes hack/kind/bootstrap.sh has already stood up the full dev cluster (mockllm, the
// gateway, and cmd/a2acaller's own image all present and loaded).
var _ = Describe("M19: agent workflows (two-agent A2A pipeline with a mid-flow approval gate; operator killed mid-run still completes; a retried step reuses the same session)", Ordered, func() {
	const (
		testNamespace = "e2e-m19"
		apiKeySecret  = "m19-gateway-key"
		agentidpNS    = "agentidp-system"
	)

	BeforeAll(func() {
		By("creating the test namespace")
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())

		By("creating a dummy provider API key secret (mockllm never validates it)")
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", apiKeySecret,
			"-n", testNamespace, "--from-literal=api-key=sk-dummy-mockllm-not-real"))
		Expect(err).NotTo(HaveOccurred())

		By("creating the GuardrailPolicy every agent below needs to get a guardian sidecar at all")
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: default-guardrails
  namespace: %s
spec:
  dlp:
    secrets: true
    action: redact
`, testNamespace))

		By("creating the ApprovalPolicy the execute step's gate resolves against")
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalPolicy
metadata:
  name: workflow-gate
  namespace: %s
spec:
  match:
    riskClasses: ["workflow-step"]
  minApprovals: 1
  ttlSeconds: 600
`, testNamespace))

		newAgent := func(agentName string) {
			applyManifestM19(fmt.Sprintf(`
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
`, agentName, testNamespace, apiKeySecret))
			waitAgentReadyM19(testNamespace, agentName)
		}
		By("creating the two agents the workflow's steps target")
		newAgent("planner")
		newAgent("executor")
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"agentworkflows,approvalrequests,agentsessions,pods", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M19 objects:\n%s\n", out)
		}
	})

	It("runs plan->execute through a suspended approval gate to completion, surviving the operator being killed while suspended", func() {
		workflowName := "plan-then-execute"
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: AgentWorkflow
metadata:
  name: %s
  namespace: %s
spec:
  steps:
  - name: plan
    agentRef: planner
    input: "draft a plan"
  - name: execute
    agentRef: executor
    dependencies: ["plan"]
    input: "execute: {{steps.plan.output}}"
    approvalGate:
      policyRef: workflow-gate
`, workflowName, testNamespace))
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "agentworkflow", workflowName, "--ignore-not-found"))
		})

		By("waiting for the plan step to succeed and the execute step's gate to suspend")
		var approvalRequestName string
		Eventually(func(g Gomega) {
			planPhase, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentworkflow", workflowName,
				"-o", `jsonpath={.status.steps[?(@.name=="plan")].phase}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(planPhase)).To(Equal("Succeeded"))

			execPhase, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentworkflow", workflowName,
				"-o", `jsonpath={.status.steps[?(@.name=="execute")].phase}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(execPhase)).To(Equal("AwaitingApproval"))

			arName, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentworkflow", workflowName,
				"-o", `jsonpath={.status.steps[?(@.name=="execute")].approvalRequestRef}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(arName)).NotTo(BeEmpty())
			approvalRequestName = strings.TrimSpace(arName)
		}, 60*time.Second, 2*time.Second).Should(Succeed())

		By("killing the operator pod WHILE the gate is genuinely suspended")
		_, err := utils.Run(exec.Command("kubectl", "-n", agentidpNS, "delete", "pod",
			"-l", "control-plane=controller-manager"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", agentidpNS, "rollout", "status",
			"deployment/agentidp-controller-manager", "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())

		By("confirming the gate is still exactly where it was left — no state lost")
		stillAwaiting, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentworkflow", workflowName,
			"-o", `jsonpath={.status.steps[?(@.name=="execute")].phase}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(stillAwaiting)).To(Equal("AwaitingApproval"))

		By("approving the held step via an RBAC-gated kubectl status patch")
		// Retried, not a single call: kubectl's own "rollout status ... successfully rolled
		// out" above only reflects the restarted operator pod's plain readiness probe —
		// its webhook TLS listener (cert-watcher init) can still be a beat behind, so an
		// admission-webhook-gated write issued immediately after can transiently hit
		// "connection refused" on agentidp-webhook-service. Found live building this
		// suite: this is a real gap in the DRILL's own timing, not evidence the reconciler
		// lost anything — the "gate is still exactly where it was left" check just above
		// already proved that against the plain (non-webhook-gated) read path.
		patch := fmt.Sprintf(`[{"op":"add","path":"/status/decisions","value":[{"by":"kubernetes-admin","verdict":"Approve","decidedAt":"%s"}]}]`,
			time.Now().UTC().Format(time.RFC3339))
		Eventually(func(g Gomega) {
			_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "approvalrequest", approvalRequestName,
				"--subresource=status", "--type=json", "--patch", patch))
			g.Expect(err).NotTo(HaveOccurred())
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("confirming the whole workflow completes, with the plan step's real output threaded into execute's input")
		Eventually(func(g Gomega) {
			phase, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentworkflow", workflowName,
				"-o", `jsonpath={.status.phase}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(phase)).To(Equal("Succeeded"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())

		output, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentworkflow", workflowName,
			"-o", `jsonpath={.status.steps[?(@.name=="execute")].outputSummary}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(ContainSubstring("draft a plan"),
			"the execute step's own output should show the plan step's real output was substituted into its input, not the raw placeholder")
	})

	It("reuses the same AgentSession when a step's deterministic identity is replayed by a fresh pod, exactly what Argo's own retryStrategy would produce", func() {
		workflowName := "single-step-retry"
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: AgentWorkflow
metadata:
  name: %s
  namespace: %s
spec:
  steps:
  - name: only-step
    agentRef: planner
    input: "draft a plan"
`, workflowName, testNamespace))
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "agentworkflow", workflowName, "--ignore-not-found"))
		})

		By("waiting for the step to complete once")
		var workflowUID string
		Eventually(func(g Gomega) {
			phase, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentworkflow", workflowName,
				"-o", `jsonpath={.status.steps[?(@.name=="only-step")].phase}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(phase)).To(Equal("Succeeded"))

			uid, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentworkflow", workflowName, "-o", `jsonpath={.metadata.uid}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(uid)).NotTo(BeEmpty())
			workflowUID = strings.TrimSpace(uid)
		}, 60*time.Second, 2*time.Second).Should(Succeed())

		countSessions := func() int {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions",
				"-l", "platform.agentidp.io/agent=planner", "-o", `jsonpath={.items[*].metadata.name}`))
			Expect(err).NotTo(HaveOccurred())
			return len(strings.Fields(out))
		}
		// The baseline is NOT necessarily 1: this spec shares the suite's "planner" agent
		// with the earlier suspended-gate spec (an Ordered container, so specs run in
		// sequence against the SAME BeforeAll-created agents) — that spec's own "plan"
		// step already minted its own, unrelated planner session. What this spec actually
		// proves is that THIS step's own real invocation, then a same-identity replay of
		// it, together add exactly one net-new session, not two.
		before := countSessions()

		// pkg/agentworkflow.TaskID's own exact scheme: "awf-<workflow-uid>-<step-name>" —
		// duplicated here (not imported: this package deliberately has no dependency on
		// the operator's own Go modules) since reproducing Argo's own retryStrategy
		// mechanics live is out of scope; the property under test is cmd/a2acaller's own
		// contract given an identical --context-id, which a hand-run pod exercises exactly
		// as faithfully as a real Argo-driven retry pod would.
		contextID := fmt.Sprintf("awf-%s-only-step", workflowUID)

		By("running a second a2acaller pod with the SAME deterministic context id — simulating a retried step")
		podName := "retry-probe-" + workflowUID[:8]
		manifest := fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
spec:
  restartPolicy: Never
  containers:
  - name: a2acaller
    image: ghcr.io/intutic/a2acaller:dev
    imagePullPolicy: IfNotPresent
    args:
    - "--gateway-name=agentidp-gateway"
    - "--gateway-namespace=%s"
    - "--agent-namespace=%s"
    - "--agent-ref=planner"
    - "--input=draft a plan"
    - "--context-id=%s"
    - "--output-path=/tmp/output.json"
    - "--token-file=/var/run/secrets/agentidp/gateway/token"
    volumeMounts: [{name: gateway-token, mountPath: /var/run/secrets/agentidp/gateway, readOnly: true}]
  # The same caller as the workflow's own step pod — it runs in the pipelines namespace as its
  # default service account, with the same projected token for the gateway — so the replay
  # continues that step's conversation, which the gateway keeps to the caller that opened it.
  volumes:
  - name: gateway-token
    projected:
      sources:
      - serviceAccountToken: {audience: agentidp-gateway, expirationSeconds: 3600, path: token}
`, podName, pipelinesNamespaceM19, agentidpNS, testNamespace, contextID)
		applyManifestM19(manifest)
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", pipelinesNamespaceM19, "delete", "pod", podName, "--ignore-not-found"))
		})

		Eventually(func(g Gomega) {
			phase, err := utils.Run(exec.Command("kubectl", "-n", pipelinesNamespaceM19, "get", "pod", podName, "-o", `jsonpath={.status.phase}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(phase)).To(Equal("Succeeded"), "the retry-probe pod should complete like any other a2acaller invocation")
		}, 45*time.Second, 2*time.Second).Should(Succeed())

		Expect(countSessions()).To(Equal(before),
			"a step replayed with the identical deterministic identity must reuse the SAME AgentSession, not mint a second one")
	})
})

// pipelinesNamespaceM19 is where every AgentWorkflow's Argo Workflow and its step pods run
// (values argoWorkflows' pipelines namespace), as that namespace's default service account.
const pipelinesNamespaceM19 = "agentidp-pipelines"

func applyManifestM19(manifest string) {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	Expect(err).NotTo(HaveOccurred())
}

func waitAgentReadyM19(namespace, agentName string) {
	Eventually(func(g Gomega) {
		out, err := utils.Run(exec.Command("kubectl", "-n", namespace, "get", "managedagent", agentName,
			"-o", `jsonpath={.status.conditions[?(@.type=="HarnessReady")].status}{"\n"}{.status.conditions[?(@.type=="SandboxReady")].status}`))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out).To(Equal("True\nTrue"))
	}, 90*time.Second, 2*time.Second).Should(Succeed())
}
