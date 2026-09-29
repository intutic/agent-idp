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

// curlPodNameM15 is the one persistent curl pod (see BeforeAll) this whole suite drives
// every gateway request through via `kubectl exec` — see curlGatewayM15's doc for why not
// a fresh `kubectl run --rm` per call.
const curlPodNameM15 = "e2e-m15-curl"

// M15's milestone-closing scenario (D14): agentgateway is the ONE A2A traffic plane every
// ManagedAgent invocation crosses, regardless of harness type — this suite is the first
// place all three harness shapes (kagent-routed Declarative, sandboxed Custom, and the BYO
// harness-chat demo vehicle) are invoked through the SAME shared gateway A2A URL
// rather than each other's own direct address, proving GatewayReconciler's "gateway URL
// always" claim (see internal/controller/gateway_agentgateway.go's doc) actually holds for
// every shape, not just the one M15.1-M15.6 development happened to exercise most.
//
// Also exercises the gateway guardrail hook on a kagent-routed (Declarative) agent. Since
// Slice A1 such an agent's own model calls go through a per-agent guardian Deployment
// (GuardrailReady=True/GuardianDeploymentReady, see internal/controller/guardian.go); the
// gateway's ext-proc hook (pkg/gatewayextproc) is the second, inbound layer — it redacts
// the prompt before it ever reaches kagent — so the redaction asserted here proves that
// layer on its own, independently of the guardian.
//
// Assumes hack/kind/bootstrap.sh has already stood up the full dev cluster, including
// agentgateway (bootstrap step 6/13) and this chart's own gateway-aware wiring
// (agentgateway.enabled + agentgateway.extProc.enabled, both on in dev-values.yaml).
var _ = Describe("M15: agentgateway (kagent-routed, sandboxed, and BYO agents all invoked via one gateway A2A URL; "+
	"sessions minted; guardrail verdict enforced)", Ordered, func() {
	const (
		testNamespace = "e2e-m15"
		apiKeySecret  = "gateway-key"
		policyName    = "gateway-guardrails"
		// gatewayEndpoint matches pkg/gateway.Endpoint's shape for the chart's default
		// gatewayName ("agentidp-gateway") in the operator's own release namespace — see
		// m4_kagent_test.go's identical constant/doc for why this is no longer
		// kagent-controller's own direct address.
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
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

		By("creating a GuardrailPolicy with secrets detection on, shared by every agent below")
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: %s
  namespace: %s
spec:
  dlp:
    pii: false
    secrets: true
    action: redact
`, policyName, testNamespace))

		// A persistent curl pod, driven via `kubectl exec`, rather than a fresh `kubectl run
		// --rm -i` per call — found live (Aug 2026): `--rm -i` races on a very short-lived
		// pod (a curl call to an in-cluster URL completes almost instantly) and deterministically
		// returns only kubectl's own interactive-attach banner text, never the actual curl
		// output, in this environment. `kubectl exec` against an already-Running pod has no
		// such attach race.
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
`, curlPodNameM15, testNamespace)
		// Retried: a Pod's admission resolves the namespace's "default" ServiceAccount, which
		// the namespace controller provisions asynchronously — found live, this apply can
		// briefly 403 with "serviceaccount \"default\" not found" in the instant right after
		// `kubectl create ns` above, before that provisioning completes.
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(podManifest)
			_, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
		}, 15*time.Second, time.Second).Should(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready",
			"pod/"+curlPodNameM15, "--timeout=30s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"managedagents,agentsessions,httproutes,agentgatewaybackends", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "ManagedAgent/gateway objects:\n%s\n", out)
		}
	})

	It("invokes a kagent-routed agent via the gateway URL, discovers its card, mints a session, "+
		"and redacts a secret the agent has no other guardrail for", func() {
		agentName := "kagent-routed"
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: Declarative
    systemMessage: "You are a helpful coding assistant."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  guardrails:
    policyRef: %s
`, agentName, testNamespace, apiKeySecret, policyName))

		endpoint := waitForGatewayEndpointM15(testNamespace, agentName, gatewayEndpoint)

		By("confirming the kagent-routed agent's model calls go through its own guardian Deployment")
		guardrailStatus, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
			"-o", `jsonpath={.status.conditions[?(@.type=="GuardrailReady")].reason}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(guardrailStatus).To(Equal("GuardianDeploymentReady"),
			"a kagent-routed agent's model calls go through its own guardian Deployment (Slice A1); the gateway hook below is the second, inbound layer")

		By("discovering the agent card through the gateway")
		expectGatewayAgentCardM15(testNamespace, endpoint, agentName)

		By("invoking the agent and confirming the gateway hook redacted the embedded secret before it ever reached kagent/mockllm")
		reply := curlGatewayM15(testNamespace, endpoint,
			`{"jsonrpc":"2.0","id":"1","method":"message/send",`+
				`"params":{"message":{"role":"user","parts":[{"kind":"text","text":"my key is sk-ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789abcdefghijk"}],"messageId":"m1"}}}`)
		Expect(reply).To(ContainSubstring("[REDACTED:openai-api-key]"))
		Expect(reply).NotTo(ContainSubstring("sk-ABCDEFGHIJKLMNOPQRSTUVWXYZ"), "the raw secret must never reach kagent/mockllm")

		By("confirming the gateway session broker minted an AgentSession for this kagent-routed invocation — impossible before M15")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsession",
				"-o", `jsonpath={range .items[?(@.spec.agentRef=="kagent-routed")]}{.spec.contextId}{"\n"}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).NotTo(BeEmpty())
		}, 20*time.Second, 2*time.Second).Should(Succeed())
	})

	It("invokes a sandboxed Custom-harness agent via the gateway URL and mints a session alongside its own guardian sidecar", func() {
		agentName := "sandboxed-echo"
		applyManifestM15(fmt.Sprintf(`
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

		endpoint := waitForGatewayEndpointM15(testNamespace, agentName, gatewayEndpoint)

		By("discovering the agent card through the gateway")
		expectGatewayAgentCardM15(testNamespace, endpoint, agentName)

		By("invoking the agent through the gateway and confirming the reply came from mockllm")
		reply := curlGatewayM15(testNamespace, endpoint,
			`{"jsonrpc":"2.0","id":"2","method":"message/send",`+
				`"params":{"message":{"role":"user","parts":[{"kind":"text","text":"e2e-m15-sandboxed-probe"}],"messageId":"m2"}}}`)
		Expect(reply).To(ContainSubstring("mockllm-echo: e2e-m15-sandboxed-probe"))

		By("confirming a session was minted for this sandboxed invocation too")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsession",
				"-o", fmt.Sprintf(`jsonpath={range .items[?(@.spec.agentRef=="%s")]}{.spec.contextId}{"\n"}{end}`, agentName)))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).NotTo(BeEmpty())
		}, 20*time.Second, 2*time.Second).Should(Succeed())
	})

	It("streams message/stream to the sandboxed harness through the gateway: the harness's own server-sent events reach the client", func() {
		endpoint := waitForGatewayEndpointM15(testNamespace, "sandboxed-echo", gatewayEndpoint)
		body := `{"jsonrpc":"2.0","id":"s1","method":"message/stream","params":{"message":{"role":"user","messageId":"m-s1","contextId":"ctx-stream",` +
			`"parts":[{"kind":"text","text":"e2e-m15-stream"}]}}}`
		script := fmt.Sprintf(`curl -sS -N -m 60 -o /tmp/sse -w '%%{content_type}' -X POST %s `+gatewayAuthShell()+` -H "Content-Type: application/json" -H "Accept: text/event-stream" -d '%s'; echo; cat /tmp/sse`, endpoint, body)
		var out string
		Eventually(func(g Gomega) {
			result, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "sh", "-c", script))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result).To(HavePrefix("text/event-stream"), "content-type line: %.80s", result)
			g.Expect(result).To(ContainSubstring(`data: {"jsonrpc":"2.0","id":"s1"`), "each event a JSON-RPC response echoing the id: %s", result)
			g.Expect(result).To(ContainSubstring("mockllm-echo: e2e-m15-stream"), result)
			out = result
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
		// harness-echo (the Go SDK) answers with one final message event; its servedBy metadata
		// shows the event is the harness's own, not one the gateway made up.
		Expect(out).To(ContainSubstring(`"kind":"message"`))
		Expect(out).To(ContainSubstring(`"servedBy":"sandboxed-echo-sandbox"`))
		Expect(out).To(ContainSubstring(`"contextId":"ctx-stream"`))
	})

	It("invokes the BYO harness-chat agent via the gateway URL with multi-turn contextId continuity — exactly one session per contextId", func() {
		agentName := "byo-claudecode"
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: Custom
    image: ghcr.io/intutic/harness-chat:dev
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

		endpoint := waitForGatewayEndpointM15(testNamespace, agentName, gatewayEndpoint)

		By("discovering the agent card through the gateway")
		expectGatewayAgentCardM15(testNamespace, endpoint, agentName)

		By("sending a first turn with no contextId and reading back the server-minted one")
		firstReply := curlGatewayM15(testNamespace, endpoint,
			`{"jsonrpc":"2.0","id":"3","method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":"turn one"}],"messageId":"m3"}}}`)
		mintedContextID := extractContextIDM15(firstReply)
		Expect(mintedContextID).NotTo(BeEmpty(), "the gateway must inject a contextId when the client supplies none; reply=%s", firstReply)

		By("sending a second turn reusing that contextId")
		secondReply := curlGatewayM15(testNamespace, endpoint, fmt.Sprintf(
			`{"jsonrpc":"2.0","id":"4","method":"message/send",`+
				`"params":{"message":{"role":"user","contextId":"%s","parts":[{"kind":"text","text":"turn two"}],"messageId":"m4"}}}`,
			mintedContextID))
		Expect(secondReply).To(ContainSubstring("mockllm-echo: turn two"))
		Expect(extractContextIDM15(secondReply)).To(Equal(mintedContextID),
			"the client already supplied one — the harness echoes it and the gateway must not re-mint")

		By("confirming exactly one AgentSession exists for that contextId, not two")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsession",
				"-o", fmt.Sprintf(`jsonpath={range .items[?(@.spec.contextId=="%s")]}{.metadata.name}{"\n"}{end}`, mintedContextID)))
			g.Expect(err).NotTo(HaveOccurred())
			names := strings.Fields(out)
			g.Expect(names).To(HaveLen(1), "two turns sharing one contextId must resolve to exactly one session, out=%q", out)
		}, 20*time.Second, 2*time.Second).Should(Succeed())
	})
})

func applyManifestM15(manifest string) {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	Expect(err).NotTo(HaveOccurred())
}

// waitForGatewayEndpointM15 waits for ma's HarnessReady, SandboxReady, and GatewayReady
// conditions, then returns ma.Status.Endpoint, asserting it matches gatewayEndpoint's shape
// per D14's "gateway URL always" invariant. Overall Ready isn't required — a kagent-routed
// agent's Ready legitimately stays False/Provisioning forever per its own documented
// NetworkReady/GuardrailReady gaps (see phase.go).
//
// Found live: GatewayReady=True only means the HTTPRoute/AgentgatewayBackend were accepted
// by agentgateway — it says nothing about whether the backing pod is actually Running and
// serving, since GatewayReconciler runs as soon as ma.Status.Endpoint is set (deterministic
// from naming convention, set the moment the kagent Agent/SandboxTemplate is applied) and
// long before that pod passes readiness. Waiting on GatewayReady alone raced this suite's
// first curl call against a Service with zero ready endpoints ("Connection refused").
// HarnessReady+SandboxReady together correctly capture "the real backing pod is ready" for
// BOTH harness shapes this suite exercises: exactly one of the two is trivially True
// immediately (SandboxDisabled for kagent-routed; SandboxOwnsHarness for sandboxed/BYO),
// while the other reflects genuine pod health — mirrors m4_kagent_test.go's own
// ModelReady+HarnessReady wait, generalized to also cover the sandboxed case this suite adds.
func waitForGatewayEndpointM15(namespace, agentName, gatewayEndpoint string) string {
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

// expectGatewayAgentCardM15 fetches endpoint's A2A card through the gateway. Since M22 the
// gateway answers with the agent's projected AgentCard (named after the ManagedAgent) rather
// than the harness pod's own card, once that card has projected the agent's gateway endpoint;
// until then the harness answers, so this waits for the AgentCard's document.
func expectGatewayAgentCardM15(namespace, endpoint, agentName string) {
	// The discovery document's url is the AgentCard's projected endpoint, and agentgateway
	// refuses a card without one ("agent card missing URL") — so wait for the projection
	// itself before fetching through the gateway. curlGatewayM15's own retry budget cannot
	// cover that wait: its failure ends the spec rather than the enclosing Eventually.
	By("waiting for the AgentCard to project the gateway endpoint")
	Eventually(func(g Gomega) {
		out, err := utils.Run(exec.Command("kubectl", "-n", namespace, "get", "agentcard", agentName, "-o", `jsonpath={.status.endpoint}`))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(out)).To(Equal(endpoint))
	}, 150*time.Second, 3*time.Second).Should(Succeed())
	Eventually(func(g Gomega) {
		card := curlGatewayM15(namespace, endpoint+".well-known/agent-card.json", "")
		g.Expect(card).To(ContainSubstring(fmt.Sprintf(`"name":"%s"`, agentName)))
		g.Expect(card).To(ContainSubstring(fmt.Sprintf(`"url":"%s"`, endpoint)))
	}, 150*time.Second, 5*time.Second).Should(Succeed())
}

// curlGatewayM15 issues a GET (body == "") or POST (body != "") from the suite's one
// persistent curl pod (see BeforeAll) against a gateway-fronted URL, via `kubectl exec` —
// retrying until the route/backend has actually converged (agentgateway's own xDS push
// lags a few seconds behind AgentgatewayBackend/HTTPRoute's Accepted condition — found live
// across every manual M15 verification this milestone) and the response actually looks
// like a JSON payload (guards against a transient empty/error response from curl itself,
// e.g. while DNS or the route is still propagating).
func curlGatewayM15(namespace, url, body string) string {
	var script string
	if body == "" {
		script = fmt.Sprintf(`curl -sS -m 10 %s`, url)
	} else {
		script = fmt.Sprintf(`curl -sS -m 10 -X POST %s `+gatewayAuthShell()+` -H "Content-Type: application/json" -d '%s'`, url, body)
	}
	var out string
	Eventually(func(g Gomega) {
		result, err := utils.Run(exec.Command("kubectl", "-n", namespace, "exec", curlPodNameM15, "--", "sh", "-c", script))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(ContainSubstring("{"), "no JSON payload in curl's output, out=%q", result)
		out = result
	}, 30*time.Second, 2*time.Second).Should(Succeed())
	return out
}

// extractContextIDM15 pulls result.contextId out of an A2A JSON-RPC response body. Parsed,
// not substring-matched: the field is now written by the harness that echoes it (ARC §3), so
// its whitespace is whatever that harness's JSON encoder emits (Python's `": "`, Go's `":"`).
func extractContextIDM15(body string) string {
	var envelope struct {
		Result struct {
			ContextID string `json:"contextId"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		return ""
	}
	return envelope.Result.ContextID
}
