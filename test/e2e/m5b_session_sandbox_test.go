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

// M5b: sandbox.scope=session. One Custom (harness-echo) agent with per-session sandboxes,
// invoked through the gateway: two contextIds are answered by two different pods (harness-echo
// reports its hostname in the reply's metadata.servedBy); a second turn on the first
// contextId is sticky; there is no agent-level claim; ending a session releases its claim and
// the router answers 410; deleting the agent takes every session, claim, pool and template
// with it. M5/M15/M25 in the same lane are the scope=agent regression.
var _ = Describe("M5b: per-session sandboxes (two contextIds land on two pods through the gateway; sticky; released on session end; nothing agent-level)", Ordered, func() {
	const (
		testNamespace   = "e2e-m5b"
		agentName       = "session-scoped"
		curlPod         = "e2e-m5b-curl"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)
	agentURL := fmt.Sprintf("%s/a2a/%s/%s/", gatewayEndpoint, testNamespace, agentName)

	// send posts one A2A message/send with contextID through the gateway from the persistent
	// curl pod and returns the HTTP status and body. It retries transport-level failures only;
	// the caller decides what a 503 (sandbox still starting) means.
	send := func(contextID, text string) (int, string) {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user","messageId":"m-%d","contextId":"%s","parts":[{"kind":"text","text":"%s"}]}}}`,
			time.Now().UnixNano(), contextID, text)
		script := fmt.Sprintf(`curl -sS -m 60 -o /tmp/out -w '%%{http_code}' -X POST %s `+gatewayAuthShell()+` -H "Content-Type: application/json" -d '%s'; echo; cat /tmp/out`, agentURL, body)
		var status int
		var out string
		Eventually(func(g Gomega) {
			result, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPod, "--", "sh", "-c", script))
			g.Expect(err).NotTo(HaveOccurred())
			lines := strings.SplitN(strings.TrimSpace(result), "\n", 2)
			g.Expect(lines).To(HaveLen(2), "want a status line and a body, got %q", result)
			_, err = fmt.Sscanf(lines[0], "%d", &status)
			g.Expect(err).NotTo(HaveOccurred())
			out = lines[1]
		}, 60*time.Second, 3*time.Second).Should(Succeed())
		return status, out
	}
	// converse retries send until the session's sandbox has started (the router answers 503
	// with Retry-After while a cold pod comes up) and returns the pod that served the turn.
	converse := func(contextID, text string) string {
		var servedBy string
		Eventually(func(g Gomega) {
			status, out := send(contextID, text)
			g.Expect(status).To(Equal(200), "body: %s", out)
			g.Expect(out).To(ContainSubstring("mockllm-echo"), "body: %s", out)
			servedBy = jsonStringField(out, "servedBy")
			g.Expect(servedBy).NotTo(BeEmpty(), "harness-echo must report metadata.servedBy: %s", out)
		}, 240*time.Second, 5*time.Second).Should(Succeed())
		return servedBy
	}
	sessionNames := func() []string {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions", "-l", "platform.agentidp.io/agent="+agentName,
			"-o", "jsonpath={range .items[*]}{.metadata.name}{\"\\n\"}{end}"))
		Expect(err).NotTo(HaveOccurred())
		return strings.Fields(out)
	}

	BeforeAll(func() {
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "create", "secret", "generic", "openai-api-key", "--from-literal=api-key=dummy"))
		Expect(err).NotTo(HaveOccurred())
		// The default GuardrailPolicy the webhook points every agent at. With it present the
		// per-agent pool's template carries the guardian sidecar, and the sidecar is what the
		// dev cluster's mockllm NetworkPolicy admits (pods labelled inject-guardian) — the same
		// setup M15/M25 rely on; without it the harness would call mockllm directly and be
		// dropped by that policy.
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: default-guardrails
  namespace: %s
spec:
  dlp:
    pii: false
    secrets: true
    action: redact
`, testNamespace))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "run", curlPod, "--image=curlimages/curl:latest",
			"--restart=Never", "--command", "--", "sleep", "3600"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", agentName, "--ignore-not-found", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent,agentsessions,sandboxclaims,sandboxes,sandboxwarmpools,pods", "-o", "wide"))
			sessions, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions", "-o", "yaml"))
			router, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deploy/agentidp-gateway-extproc", "--tail=80"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nsessions:\n%s\nrouter logs:\n%s\n", out, sessions, router)
		}
	})

	It("becomes ready with a per-agent pool but no agent-level claim", func() {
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
    systemMessage: "You echo."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: openai-api-key
  sandbox:
    enabled: true
    scope: session
    ttlSeconds: 600
`, agentName, testNamespace))

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={.status.conditions[?(@.type=="SandboxReady")].reason}|{.status.conditions[?(@.type=="GatewayReady")].status}|{.status.endpoint}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("SandboxClaimsPerSession|True|" + agentURL))
		}, 180*time.Second, 3*time.Second).Should(Succeed())

		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "sandboxwarmpool", agentName+"-sandbox-pool"))
		Expect(err).NotTo(HaveOccurred(), "the per-agent pool exists")
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "sandboxclaim", agentName+"-sandbox", "--ignore-not-found"))
		Expect(strings.TrimSpace(out)).To(BeEmpty(), "no agent-level claim for scope=session")
	})

	var podA, podB string
	It("answers two contextIds from two different sandbox pods, and stays sticky per contextId", func() {
		podA = converse("ctx-a", "first turn for a")
		podB = converse("ctx-b", "first turn for b")
		Expect(podB).NotTo(Equal(podA), "two sessions must not share a sandbox")

		Expect(converse("ctx-a", "second turn for a")).To(Equal(podA), "a contextId stays on its own sandbox")

		names := sessionNames()
		Expect(names).To(HaveLen(2))
		for _, n := range names {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsession", n, "-o",
				`jsonpath={.status.sandboxClaimRef}|{.status.endpoint}|{.status.conditions[?(@.type=="SandboxReady")].reason}`))
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(HavePrefix(n+"-sandbox|http://"), "session %s: %s", n, out)
			Expect(out).To(HaveSuffix("|SandboxClaimReady"), "session %s: %s", n, out)
			_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "sandboxclaim", n+"-sandbox"))
			Expect(err).NotTo(HaveOccurred())
		}
	})

	It("refreshes a session's idle TTL from its routed turns: last-activity is stamped and the claim's shutdownTime follows it", func() {
		var sessionB string
		for _, n := range sessionNames() {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsession", n, "-o", "jsonpath={.spec.contextId}"))
			Expect(err).NotTo(HaveOccurred())
			if out == "ctx-b" {
				sessionB = n
			}
		}
		Expect(sessionB).NotTo(BeEmpty())

		// The turn that created the session was its first routed request: the router stamped
		// it then. ttlSeconds is 600 on this agent, so the claim's shutdownTime must sit at the
		// stamp plus ten minutes (the reconciler refreshes within its 60 s slack), which is
		// strictly later than creation plus ten minutes would have been had nothing stamped it.
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsession", sessionB, "-o",
				`jsonpath={.metadata.creationTimestamp}|{.metadata.annotations.platform\.agentidp\.io/last-activity}`))
			g.Expect(err).NotTo(HaveOccurred())
			parts := strings.Split(strings.TrimSpace(out), "|")
			g.Expect(parts).To(HaveLen(2))
			g.Expect(parts[1]).NotTo(BeEmpty(), "the router stamps last-activity on the session it routed to")
			created, err := time.Parse(time.RFC3339, parts[0])
			g.Expect(err).NotTo(HaveOccurred())
			stamped, err := time.Parse(time.RFC3339, parts[1])
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(stamped).NotTo(BeTemporally("<", created.Add(-time.Second)))

			raw, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "sandboxclaim", sessionB+"-sandbox", "-o",
				`jsonpath={.spec.lifecycle.shutdownTime}`))
			g.Expect(err).NotTo(HaveOccurred())
			shutdown, err := time.Parse(time.RFC3339, strings.TrimSpace(raw))
			g.Expect(err).NotTo(HaveOccurred(), "shutdownTime: %q", raw)
			g.Expect(shutdown).To(BeTemporally(">=", stamped.Add(10*time.Minute).Add(-90*time.Second)),
				"the idle deadline is anchored on the last routed turn, not on creation")
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("releases the claim when a session ends, and the router answers 410 for it", func() {
		var sessionA string
		for _, n := range sessionNames() {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsession", n, "-o", "jsonpath={.spec.contextId}"))
			Expect(err).NotTo(HaveOccurred())
			if out == "ctx-a" {
				sessionA = n
			}
		}
		Expect(sessionA).NotTo(BeEmpty())
		now := time.Now().UTC().Format(time.RFC3339)
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "agentsession", sessionA, "--subresource=status",
			"--type=merge", "-p", fmt.Sprintf(`{"status":{"endedAt":"%s"}}`, now)))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "sandboxclaim", sessionA+"-sandbox", "--ignore-not-found"))
			g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "the ended session's claim must be released")
			reason, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsession", sessionA, "-o",
				`jsonpath={.status.conditions[?(@.type=="SandboxReady")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(reason).To(Equal("SandboxReleased"))
		}, 120*time.Second, 3*time.Second).Should(Succeed())

		Eventually(func(g Gomega) {
			status, out := send("ctx-a", "after the end")
			g.Expect(status).To(Equal(410), "body: %s", out)
		}, 60*time.Second, 3*time.Second).Should(Succeed())

		Expect(converse("ctx-b", "b is still alive")).To(Equal(podB), "the other session is untouched")
	})

	It("deletes every session, claim, pool and template with the agent", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", agentName, "--wait=true", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions,sandboxclaims,sandboxwarmpools,sandboxtemplates.extensions.agents.x-k8s.io", "-o", "name"))
			g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "leftovers: %s", out)
		}, 120*time.Second, 3*time.Second).Should(Succeed())
	})
})

// jsonStringField pulls a top-level-ish string field out of a JSON body by plain search —
// the substring convention harness-echo's Go encoder guarantees (`":"`, no space).
func jsonStringField(body, field string) string {
	marker := `"` + field + `":"`
	i := strings.Index(body, marker)
	if i == -1 {
		return ""
	}
	rest := body[i+len(marker):]
	j := strings.Index(rest, `"`)
	if j == -1 {
		return ""
	}
	return rest[:j]
}
