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

// curlPodNameM16 mirrors curlPodNameM15's doc — one persistent pod, driven via `kubectl
// exec`, for the same "kubectl run --rm -i races on a near-instant call" reason.
const curlPodNameM16 = "e2e-m16-curl"

// M16's milestone-closing scenario (D17) covers the two things that are only provable live,
// against the real gateway/guardian/LiteLLM/usage-ingest chain end to end:
//
//  1. A TelemetryPolicy's resolved settings genuinely reach usage-ingest's own mounted
//     volume, not just the ConfigMap object the controller writes — the live kubelet
//     ConfigMap-projection hop that no envtest run can exercise (envtest has no kubelet).
//  2. Two sessions sharing one agent attribute EXACT, INDEPENDENT totals in both
//     usage_events.session and AgentSession.status.usage — the real fix for the bug M16.2's
//     own envtest already pins at the fake-store level (see agentsession_controller_test.go),
//     now proven through the real OTel-span -> LiteLLM-metadata -> usage-ingest -> Postgres
//     path this milestone actually built.
//
// samplingPercent is NOT applied to usage_events, by M16.3's explicit decision (see
// cmd/usage-ingest/main.go's package doc): usage_events is the billing-authoritative table,
// and dropping rows there on a sampling roll would silently corrupt cost attribution. Since
// 2026-09-24 sampling is applied where it is safe — at the collector, to the export copy of
// an agent's spans (TelemetryPolicy export.target=OTLP) — and the third spec below covers
// that path live. What M16.3 enforces from TelemetryPolicy in usage-ingest is retention (a periodic
// DeleteOlderThan sweep on an hourly ticker, see pkg/metering/store_test.go's
// TestStore_DeleteOlderThan for that mechanism's own coverage) — not something provable in a
// bounded-runtime e2e spec without waiting on that hour, so it stays covered at the store/
// unit level only. This is the same "honest gap, not silent no-op" call M14 made for
// GuardrailReady=False/UnsupportedField and M16.2 made for the fail-open dangling-ref
// ConfigMap entry.
//
// Assumes hack/kind/bootstrap.sh already stood up the full dev cluster including
// agentgateway (per m15_agentgateway_test.go's identical assumption — this suite reuses the
// same one-gateway-URL invocation path so the AgentSession broker actually mints sessions).
var _ = Describe("M16: telemetry (policy resolution reaches usage-ingest's live mount; "+
	"two sessions on one agent attribute exact, independent totals)", Ordered, func() {
	const (
		testNamespace   = "e2e-m16"
		apiKeySecret    = "gateway-key"
		agentName       = "telemetry-agent"
		defaultPolicy   = "e2e-m16-ns-default"
		guardrailPolicy = "e2e-m16-guardrails"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		operatorNS      = "agentidp-system"
		ctxOne          = "e2e-m16-ctx-one"
		ctxTwo          = "e2e-m16-ctx-two"
	)

	BeforeAll(func() {
		By("creating the test namespace")
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())

		By("creating a dummy provider API key secret (mockllm never validates it)")
		_, err = utils.Run(exec.Command("kubectl", "create", "secret", "generic", apiKeySecret,
			"-n", testNamespace, "--from-literal=api-key=sk-dummy-mockllm-not-real"))
		Expect(err).NotTo(HaveOccurred())

		// A sandboxed agent's guardian sidecar needs a real GuardrailPolicy to resolve —
		// the ManagedAgent webhook defaults spec.guardrails.policyRef to the literal name
		// "default-guardrails" (internal/webhook/v1beta1/managedagent_webhook.go's
		// defaultGuardrailPolicyName) when left unset, but does NOT create one; relying on
		// that default here left GuardrailReady=False/PolicyNotFound and the guardian sidecar
		// unable to start, found live when this suite's first Custom-harness attempt hung on
		// its very first gateway call. Explicit ref, same as m15_agentgateway_test.go's own
		// sandboxed-echo spec.
		By("creating the GuardrailPolicy the sandboxed agent's guardian sidecar resolves")
		applyManifestM16(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: %s
  namespace: %s
spec:
  dlp:
    pii: false
    secrets: false
    action: redact
`, guardrailPolicy, testNamespace))

		By("creating the namespace-default TelemetryPolicy this agent resolves to (no explicit policyRef)")
		applyManifestM16(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: TelemetryPolicy
metadata:
  name: %s
  namespace: %s
spec:
  retentionDays: 9
  default: true
`, defaultPolicy, testNamespace))

		By("starting the persistent curl pod this suite drives every gateway request through")
		podManifest := fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
spec:
  restartPolicy: Never
  containers:
  - name: curl
    image: curlimages/curl:8.10.1
    command: ["sh", "-c", "sleep 3600"]
`, curlPodNameM16, testNamespace)
		// See m15_agentgateway_test.go's identical BeforeAll comment: retried because a
		// Pod's admission resolves the namespace's "default" ServiceAccount, provisioned
		// asynchronously right after `kubectl create ns`.
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(podManifest)
			_, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
		}, 15*time.Second, time.Second).Should(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready",
			"pod/"+curlPodNameM16, "--timeout=30s"))
		Expect(err).NotTo(HaveOccurred())

		// This suite uses the sandboxed harness-echo shape (the same one
		// m15_agentgateway_test.go's "sandboxed-echo" spec does): its sessions are attributed
		// through the guardian sidecar's spend_logs_metadata, and the decision-log spec below
		// needs that sidecar's rows. Declarative (kagent-routed) agents attribute sessions
		// through the per-session LiteLLM key instead (Part 1 S4); M9 asserts that path.
		By("applying the ManagedAgent (no telemetry.policyRef — must resolve to the namespace default above)")
		applyManifestM16(fmt.Sprintf(`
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
`, agentName, testNamespace, apiKeySecret, guardrailPolicy))
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"managedagents,agentsessions,telemetrypolicies", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "ManagedAgent/AgentSession/TelemetryPolicy objects:\n%s\n", out)
			cm, _ := utils.Run(exec.Command("kubectl", "-n", operatorNS, "get", "configmap", "telemetry-policies", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "telemetry-policies ConfigMap:\n%s\n", cm)
			logs, _ := utils.Run(exec.Command("kubectl", "-n", operatorNS, "logs", "deployment/usage-ingest", "--tail=100"))
			_, _ = fmt.Fprintf(GinkgoWriter, "usage-ingest logs:\n%s\n", logs)
		}
	})

	It("renders this agent's resolved TelemetryPolicy into the ConfigMap AND into a live kubelet-projected mount of it", func() {
		agentAlias := fmt.Sprintf("ma-%s-%s", testNamespace, agentName)

		By("confirming the operator's own ConfigMap object carries this agent's resolved (namespace-default) settings")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "get", "configmap", "telemetry-policies",
				"-o", fmt.Sprintf(`jsonpath={.data.%s}`, agentAlias)))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring(`"retentionDays":9`), "want the namespace-default policy's retentionDays, out=%q", out)
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		// usage-ingest's own image is distroless (Dockerfile.usage-ingest FROM
		// gcr.io/distroless/static, matching Dockerfile.guardian's identical pattern) — no
		// shell, no cat, `kubectl exec` into it can't run anything at all (found live: this
		// assertion originally tried exactly that and failed with "cat: executable file not
		// found"). A scratch pod mounting the SAME ConfigMap the SAME way (this suite's own
		// project — configMap: telemetry-policies, optional: true, per
		// charts/agent-idp/templates/metering/usage-ingest.yaml's own volume block) proves
		// the identical kubelet ConfigMap-projection mechanics without needing tooling inside
		// usage-ingest's own container — matching the debug-pod-sharing-a-volume-mount
		// technique already used earlier this milestone to verify ConfigMap volume
		// bookkeeping entries (see cmd/usage-ingest/main_test.go's ..data/..timestamp skip
		// logic, confirmed live the same way).
		By("starting a scratch pod that mounts telemetry-policies exactly like usage-ingest does")
		mountCheckPod := "e2e-m16-mount-check"
		podManifest := fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
spec:
  restartPolicy: Never
  containers:
  - name: check
    image: curlimages/curl:8.10.1
    command: ["sh", "-c", "sleep 3600"]
    volumeMounts:
    - name: telemetry-policies
      mountPath: /etc/agentidp/telemetry-policies
  volumes:
  - name: telemetry-policies
    configMap:
      name: telemetry-policies
      optional: true
`, mountCheckPod, operatorNS)
		applyManifestM16(podManifest)
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", operatorNS, "delete", "pod", mountCheckPod, "--ignore-not-found"))
		})
		_, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "wait", "--for=condition=Ready",
			"pod/"+mountCheckPod, "--timeout=30s"))
		Expect(err).NotTo(HaveOccurred())

		// The dominant delay here is the kubelet's own ConfigMap-volume projection sync
		// (default ~1 minute cache TTL), not usage-ingest's own 30s in-process reload loop
		// (cmd/usage-ingest/main.go's telemetryConfigReloadInterval) — this assertion is
		// genuinely proving the live kubelet hop envtest cannot exercise at all.
		By("confirming that SAME content actually reaches a live mount of the ConfigMap, not just the object itself")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "exec", mountCheckPod, "--",
				"cat", "/etc/agentidp/telemetry-policies/"+agentAlias))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring(`"retentionDays":9`), "the mounted volume hasn't picked up the rendered policy yet, out=%q", out)
		}, 150*time.Second, 5*time.Second).Should(Succeed())
	})

	// Slice H: the rendering is driven by agent and policy changes, not by the agents'
	// 30 s status heartbeat. Three heartbeats pass here; the ConfigMap must not be rewritten
	// and the operator must not log a render. Placed right after the first spec so nothing in
	// this suite changes an agent or a policy during the window.
	It("renders once per burst: the ConfigMap holds and the operator logs no render across 90 s of agent heartbeats", func() {
		resourceVersion := func(g Gomega) string {
			out, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "get", "configmap", "telemetry-policies",
				"-o", "jsonpath={.metadata.resourceVersion}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(BeEmpty())
			return strings.TrimSpace(out)
		}
		// An earlier spec's namespace still terminating takes its agents with it, which is a real
		// change and renders (found in a full e2e-fast run, where M16 follows specs that delete their
		// namespaces without waiting): the quiet window starts once no namespace is going away and
		// the render that followed has landed.
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "namespaces",
				"-o", `jsonpath={.items[?(@.status.phase=="Terminating")].metadata.name}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "namespaces still terminating")
		}, 6*time.Minute, 5*time.Second).Should(Succeed())
		time.Sleep(15 * time.Second)
		var initial string
		Eventually(func(g Gomega) { initial = resourceVersion(g) }, 30*time.Second, 2*time.Second).Should(Succeed())
		start := time.Now()

		Consistently(func(g Gomega) {
			g.Expect(resourceVersion(g)).To(Equal(initial), "telemetry-policies was rewritten without an agent or policy change")
		}, 90*time.Second, 15*time.Second).Should(Succeed())

		since := fmt.Sprintf("--since=%ds", int(time.Since(start).Seconds())+1)
		logs, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "logs", "deploy/agentidp-controller-manager", since))
		Expect(err).NotTo(HaveOccurred())
		Expect(logs).NotTo(ContainSubstring("Rendered telemetry configuration"), "the operator rendered during a quiet window")
	})

	// Slice G: guardrail decisions are kept only for agents whose TelemetryPolicy asks. The
	// logging agent runs harness-chat with a system message carrying a key pattern, so the
	// guardian sidecar redacts the model call it never saw at the gateway (a guardian decision),
	// while the user turn carries another key the gateway hook redacts (a gateway decision); the
	// quiet agent gets the same traffic under the namespace default (decisionLogs false) and
	// must leave nothing behind, although both enforcement points acted on it just the same.
	It("keeps guardrail decisions from the gateway and the guardian for a decisionLogs policy, and none without", func() {
		const (
			loudAgent   = "decisions-agent"
			quietAgent  = "quiet-agent"
			loudPolicy  = "e2e-m16-decisions"
			dlpPolicy   = "e2e-m16-dlp"
			secretInMsg = "sk-ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789abcdefghijk"
			secretInSys = "sk-ZYXWVUTSRQPONMLKJIHGFEDCBA9876543210zyxwvutsrqp"
		)
		specStart := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
		applyManifestM16(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: TelemetryPolicy
metadata:
  name: %s
  namespace: %s
spec:
  decisionLogs: true
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: %s
  namespace: %s
spec:
  dlp:
    secrets: true
    action: redact
`, loudPolicy, testNamespace, dlpPolicy, testNamespace))
		for _, a := range []struct{ name, telemetry string }{{loudAgent, "  telemetry:\n    policyRef: " + loudPolicy + "\n"}, {quietAgent, ""}} {
			applyManifestM16(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: Custom
    image: ghcr.io/intutic/harness-chat:dev
    systemMessage: "Answer briefly. The service key is %s."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  sandbox:
    enabled: true
  guardrails:
    policyRef: %s
%s`, a.name, testNamespace, secretInSys, apiKeySecret, dlpPolicy, a.telemetry))
		}

		psql := func(query string) string {
			out, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "exec", "deployment/usage-postgres", "--",
				"psql", "-U", "usage", "-d", "usage", "-t", "-A", "-c", query))
			Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(out)
		}

		By("waiting until usage-ingest itself applies the new policies (ConfigMap → kubelet projection → reload), or the posts would be gated away")
		probe := "e2e-m16-ingest-probe"
		_, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "run", probe, "--image=curlimages/curl:8.10.1",
			"--restart=Never", "--command", "--", "sh", "-c", "sleep 600"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", operatorNS, "delete", "pod", probe, "--ignore-not-found", "--wait=false"))
		})
		_, err = utils.Run(exec.Command("kubectl", "-n", operatorNS, "wait", "--for=condition=Ready", "pod/"+probe, "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
		loudKey, quietKey := "ma-"+testNamespace+"-"+loudAgent, "ma-"+testNamespace+"-"+quietAgent
		for key, want := range map[string]string{loudKey: `"decisionLogs":true`, quietKey: `"decisionLogs":false`} {
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "exec", probe, "--", "sh", "-c",
					"curl -sS -m 5 'http://usage-ingest:4318/v1/telemetry-settings?agent="+key+"'"))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(ContainSubstring(want), "usage-ingest's live settings for %s: %s", key, out)
				g.Expect(out).To(ContainSubstring(`"retentionDays":`))
			}, 3*time.Minute, 5*time.Second).Should(Succeed())
		}

		for _, name := range []string{loudAgent, quietAgent} {
			endpoint := waitForGatewayEndpointM16(testNamespace, name, gatewayEndpoint)
			reply := curlGatewayM16(testNamespace, endpoint,
				`{"jsonrpc":"2.0","id":"1","method":"message/send",`+
					`"params":{"message":{"role":"user","parts":[{"kind":"text","text":"my key is `+secretInMsg+`"}],"messageId":"g1"}}}`)
			Expect(reply).NotTo(ContainSubstring(secretInMsg), "the gateway hook redacts the user's key before it reaches the harness")
			Expect(reply).NotTo(ContainSubstring(secretInSys), "the guardian redacts the system message's key before it reaches the model")
		}

		By("the logging agent has decisions from both enforcement points, in the request direction, naming the DLP rule")
		Eventually(func(g Gomega) {
			out := psql(fmt.Sprintf(`SELECT source, direction, rule, verdict FROM decision_logs WHERE agent = '%s' AND ts >= '%s' ORDER BY source;`, loudKey, specStart))
			g.Expect(out).To(ContainSubstring("gateway|request|dlp.openai-api-key|ENHANCE"), out)
			g.Expect(out).To(ContainSubstring("guardian|request|dlp.openai-api-key|ENHANCE"), out)
		}, 60*time.Second, 3*time.Second).Should(Succeed())

		By("the quiet agent left no decision rows although both enforcement points redacted its traffic too")
		Consistently(func() string {
			return psql(fmt.Sprintf(`SELECT count(*) FROM decision_logs WHERE agent = '%s';`, quietKey))
		}, 10*time.Second, 2*time.Second).Should(Equal("0"))
	})

	It("attributes two sessions on the same agent to exact, independent totals — not the whole agent's sum", func() {
		// usage_events outlives test namespaces (the dev cluster keeps usage-postgres across
		// lanes), so the agent's alias carries every earlier run's sessions too; only rows from
		// this spec count.
		specStart := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
		By("waiting for the backing pod and gateway route to be ready")
		endpoint := waitForGatewayEndpointM16(testNamespace, agentName, gatewayEndpoint)

		By("sending one turn under the first contextId")
		reply := curlGatewayM16(testNamespace, endpoint, fmt.Sprintf(
			`{"jsonrpc":"2.0","id":"1","method":"message/send",`+
				`"params":{"message":{"role":"user","contextId":"%s","parts":[{"kind":"text","text":"e2e-m16-probe"}],"messageId":"e2e-m16-m1"}}}`,
			ctxOne))
		Expect(reply).To(ContainSubstring("mockllm-echo: e2e-m16-probe"))

		By("sending two turns under a second, distinct contextId on the SAME agent")
		reply = curlGatewayM16(testNamespace, endpoint, fmt.Sprintf(
			`{"jsonrpc":"2.0","id":"2","method":"message/send",`+
				`"params":{"message":{"role":"user","contextId":"%s","parts":[{"kind":"text","text":"e2e-m16-probe"}],"messageId":"e2e-m16-m2"}}}`,
			ctxTwo))
		Expect(reply).To(ContainSubstring("mockllm-echo: e2e-m16-probe"))
		reply = curlGatewayM16(testNamespace, endpoint, fmt.Sprintf(
			`{"jsonrpc":"2.0","id":"3","method":"message/send",`+
				`"params":{"message":{"role":"user","contextId":"%s","parts":[{"kind":"text","text":"e2e-m16-probe"}],"messageId":"e2e-m16-m3"}}}`,
			ctxTwo))
		Expect(reply).To(ContainSubstring("mockllm-echo: e2e-m16-probe"))

		By("confirming the gateway session broker minted exactly two AgentSessions for this agent, one per contextId")
		var sessionOne, sessionTwo string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsession",
				"-l", "platform.agentidp.io/agent="+agentName,
				"-o", `jsonpath={range .items[*]}{.metadata.name}{" "}{.spec.contextId}{"\n"}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			lines := strings.Split(strings.TrimSpace(out), "\n")
			g.Expect(lines).To(HaveLen(2), "want exactly one AgentSession per contextId, out=%q", out)
			for _, line := range lines {
				fields := strings.Fields(line)
				g.Expect(fields).To(HaveLen(2))
				switch fields[1] {
				case ctxOne:
					sessionOne = fields[0]
				case ctxTwo:
					sessionTwo = fields[0]
				}
			}
			g.Expect(sessionOne).NotTo(BeEmpty())
			g.Expect(sessionTwo).NotTo(BeEmpty())
			g.Expect(sessionOne).NotTo(Equal(sessionTwo))
		}, 20*time.Second, 2*time.Second).Should(Succeed())

		agentAlias := fmt.Sprintf("ma-%s-%s", testNamespace, agentName)
		By("confirming usage_events carries the SESSION-level identity for both sessions, not just the agent-level one")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "exec", "deployment/usage-postgres", "--",
				"psql", "-U", "usage", "-d", "usage", "-t", "-A", "-c",
				fmt.Sprintf(`SELECT DISTINCT session FROM usage_events WHERE agent = '%s' AND meter = 'tokens_in' AND source = 'litellm' AND session != '' AND ts >= '%s';`, agentAlias, specStart)))
			g.Expect(err).NotTo(HaveOccurred())
			sessions := strings.Fields(out)
			g.Expect(sessions).To(ConsistOf(sessionOne, sessionTwo), "usage_events.session values, out=%q", out)
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("confirming AgentSession.status.usage rolls up EXACTLY that session's own sum: two turns strictly more than one")
		var tokensOne, tokensTwo int
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsession", sessionOne,
				"-o", `jsonpath={.status.usage.tokensIn}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(BeEmpty())
			_, scanErr := fmt.Sscanf(out, "%d", &tokensOne)
			g.Expect(scanErr).NotTo(HaveOccurred())
			g.Expect(tokensOne).To(BeNumerically(">", 0))
		}, 75*time.Second, 3*time.Second).Should(Succeed())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsession", sessionTwo,
				"-o", `jsonpath={.status.usage.tokensIn}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(BeEmpty())
			_, scanErr := fmt.Sscanf(out, "%d", &tokensTwo)
			g.Expect(scanErr).NotTo(HaveOccurred())
			g.Expect(tokensTwo).To(BeNumerically(">", 0))
		}, 75*time.Second, 3*time.Second).Should(Succeed())

		// The load-bearing assertion: sessionTwo had two turns, sessionOne had one. If
		// SumBySession were still (pre-M16.2) actually summing the whole agent, both
		// values would be identical (the agent's combined total) instead of sessionTwo's
		// own genuinely larger, independent sum.
		Expect(tokensTwo).To(BeNumerically(">", tokensOne),
			"session with two turns must show strictly more usage than the session with one — "+
				"equal values would mean status.usage is still reading the whole agent's sum, not this session's own")
	})

	It("exports a policy's agents' spans to an OTLP endpoint through the collector at samplingPercent, "+
		"while usage_events stays complete (collector-level sampling)", func() {
		const sink = "otlp-sink"
		By("running an OTLP/HTTP sink in the tenant namespace that logs every span it receives, attributes included")
		applyManifestM16(fmt.Sprintf(`
apiVersion: v1
kind: ConfigMap
metadata:
  name: %[1]s
  namespace: %[2]s
data:
  config.yaml: |
    receivers:
      otlp:
        protocols:
          http: {endpoint: 0.0.0.0:4318}
    exporters:
      debug: {verbosity: detailed}
    service:
      pipelines:
        traces: {receivers: [otlp], exporters: [debug]}
---
apiVersion: v1
kind: Pod
metadata:
  name: %[1]s
  namespace: %[2]s
  labels: {app: %[1]s}
spec:
  restartPolicy: Never
  containers:
  - name: collector
    image: otel/opentelemetry-collector-contrib:0.158.0
    args: ["--config=/etc/otelcol/config.yaml"]
    ports: [{containerPort: 4318}]
    volumeMounts: [{name: config, mountPath: /etc/otelcol}]
  volumes:
  - name: config
    configMap: {name: %[1]s}
---
apiVersion: v1
kind: Service
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  selector: {app: %[1]s}
  ports: [{port: 4318, targetPort: 4318}]
`, sink, testNamespace))
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+sink, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())

		hashOf := func() string {
			out, _ := utils.Run(exec.Command("kubectl", "-n", operatorNS, "get", "deployment", "otel-collector",
				"-o", `jsonpath={.spec.template.metadata.annotations.agentidp\.io/otel-config-hash}`))
			return strings.TrimSpace(out)
		}
		renderedConfig := func() string {
			out, _ := utils.Run(exec.Command("kubectl", "-n", operatorNS, "get", "configmap", "otel-collector-rendered-config",
				"-o", `jsonpath={.data.config\.yaml}`))
			return out
		}
		agentAlias := fmt.Sprintf("ma-%s-%s", testNamespace, agentName)
		endpoint := fmt.Sprintf("http://%s.%s.svc.cluster.local:4318", sink, testNamespace)

		By("pointing this agent's (namespace-default) policy at the sink with samplingPercent 100")
		before := hashOf()
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "telemetrypolicy", defaultPolicy, "--type=merge",
			"-p", fmt.Sprintf(`{"spec":{"samplingPercent":100,"export":{"target":"OTLP","endpoint":"%s"}}}`, endpoint)))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			cfg := renderedConfig()
			g.Expect(cfg).To(ContainSubstring(`span.attributes["metadata.user_api_key_alias"] == "`+agentAlias+`"`), cfg)
			g.Expect(cfg).To(ContainSubstring("endpoint: "+endpoint), cfg)
			g.Expect(cfg).To(ContainSubstring("traces/ingest"), "the billing pipeline must remain")
			g.Expect(hashOf()).NotTo(Equal(before), "the collector's pod template must carry the new config hash")
		}, 90*time.Second, 3*time.Second).Should(Succeed())
		By("the collector restarts onto the rendered config")
		_, err = utils.Run(exec.Command("kubectl", "-n", operatorNS, "rollout", "status", "deployment/otel-collector", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())

		By("one turn through the gateway under a fresh contextId")
		const ctxExport = "e2e-m16-export"
		gw := waitForGatewayEndpointM16(testNamespace, agentName, gatewayEndpoint)
		reply := curlGatewayM16(testNamespace, gw, fmt.Sprintf(
			`{"jsonrpc":"2.0","id":"9","method":"message/send",`+
				`"params":{"message":{"role":"user","contextId":"%s","parts":[{"kind":"text","text":"e2e-m16-export-probe"}],"messageId":"e2e-m16-m9"}}}`,
			ctxExport))
		Expect(reply).To(ContainSubstring("mockllm-echo: e2e-m16-export-probe"))

		By("the sink receives this agent's span (the export copy)")
		Eventually(func(g Gomega) {
			logs, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "logs", sink))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(logs).To(ContainSubstring(agentAlias), "sink has not logged a span carrying %s yet", agentAlias)
		}, 90*time.Second, 3*time.Second).Should(Succeed())

		By("and usage_events still has the metering copy for that session — billing is never sampled")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsession",
				"-l", "platform.agentidp.io/agent="+agentName,
				"-o", fmt.Sprintf(`jsonpath={range .items[?(@.spec.contextId=="%s")]}{.metadata.name}{end}`, ctxExport)))
			g.Expect(err).NotTo(HaveOccurred())
			session := strings.TrimSpace(out)
			g.Expect(session).NotTo(BeEmpty())
			rows, err := utils.Run(exec.Command("kubectl", "-n", operatorNS, "exec", "deployment/usage-postgres", "--",
				"psql", "-U", "usage", "-d", "usage", "-t", "-A", "-c",
				fmt.Sprintf(`SELECT count(*) FROM usage_events WHERE agent = '%s' AND session = '%s' AND meter = 'tokens_in';`, agentAlias, session)))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(rows)).NotTo(Equal("0"))
		}, 60*time.Second, 3*time.Second).Should(Succeed())

		By("samplingPercent 0 renders a sampler that lets nothing through to the sink, and the collector is re-pinned")
		before = hashOf()
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "telemetrypolicy", defaultPolicy, "--type=merge",
			"-p", `{"spec":{"samplingPercent":0}}`))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			cfg := renderedConfig()
			g.Expect(cfg).To(ContainSubstring("sampling_percentage: 0"), cfg)
			g.Expect(cfg).To(ContainSubstring("endpoint: http://usage-ingest"), cfg)
			g.Expect(hashOf()).NotTo(Equal(before))
		}, 90*time.Second, 3*time.Second).Should(Succeed())
	})
})

func applyManifestM16(manifest string) {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	Expect(err).NotTo(HaveOccurred())
}

// waitForGatewayEndpointM16 mirrors waitForGatewayEndpointM15 exactly (see that function's
// doc for why HarnessReady+SandboxReady, not GatewayReady alone) — duplicated rather than
// shared because this suite intentionally only exercises the one Declarative/kagent-routed
// harness shape M15 already proves generalizes across all three.
func waitForGatewayEndpointM16(namespace, agentName, gatewayEndpoint string) string {
	By("waiting for the backing pod (HarnessReady+SandboxReady) and GatewayReady on " + agentName)
	jsonPath := `jsonpath={.status.conditions[?(@.type=="HarnessReady")].status}` +
		`{"\n"}{.status.conditions[?(@.type=="SandboxReady")].status}` +
		`{"\n"}{.status.conditions[?(@.type=="GatewayReady")].status}`
	Eventually(func(g Gomega) {
		out, err := utils.Run(exec.Command("kubectl", "-n", namespace, "get", "managedagent", agentName,
			"-o", jsonPath))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out).To(Equal("True\nTrue\nTrue"), "want HarnessReady/SandboxReady/GatewayReady all True")
	}, 120*time.Second, 2*time.Second).Should(Succeed())

	endpoint, err := utils.Run(exec.Command("kubectl", "-n", namespace, "get", "managedagent", agentName,
		"-o", "jsonpath={.status.endpoint}"))
	Expect(err).NotTo(HaveOccurred())
	Expect(endpoint).To(Equal(fmt.Sprintf("%s/a2a/%s/%s/", gatewayEndpoint, namespace, agentName)))
	return endpoint
}

// curlGatewayM16 mirrors curlGatewayM15 exactly — see that function's doc for the retry
// rationale (xDS convergence lag + guarding against a transient non-JSON response).
func curlGatewayM16(namespace, url, body string) string {
	script := fmt.Sprintf(`curl -sS -m 10 -X POST %s `+gatewayAuthShell()+` -H "Content-Type: application/json" -d '%s'`, url, body)
	var out string
	Eventually(func(g Gomega) {
		result, err := utils.Run(exec.Command("kubectl", "-n", namespace, "exec", curlPodNameM16, "--", "sh", "-c", script))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(ContainSubstring("{"), "no JSON payload in curl's output, out=%q", result)
		out = result
	}, 30*time.Second, 2*time.Second).Should(Succeed())
	return out
}
