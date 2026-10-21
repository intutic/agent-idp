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
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M32: A2A v1.0 through the gateway, beside v0.3 (Agent Runtime Contract 0.2). The same agent
// answers a v1.0 client and a v0.3 one: a sandboxed harness (the Go SDK's harness-echo), a
// session-scoped one, whose conversation stays on one sandbox whichever version each turn uses,
// and a Declarative agent — on kagent 1.0 through the session router's bridge, on kagent 0.10
// through the router's translation to kagent's own v0.3 server. A harness whose class declares
// one A2A version is served in both: the router translates the other, agent- and session-scoped
// alike (its log says so). Task calls find their task: a session-scoped agent's task ids come
// back scoped to their session, the ext-proc routes a task call by that id, and the router
// refuses an id it did not hand out. Every agent's card, served by the gateway, lists both.
var _ = Describe("M32: A2A v1.0 (v1.0 and v0.3 clients against the same sandboxed, session-scoped and Declarative agents through the gateway; task calls routed by scoped task id)", Ordered, func() {
	const (
		testNamespace   = "e2e-m32"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)
	kagentV1 := false
	const (
		legacyClass = "m32-legacy-a2a03"
		v1OnlyClass = "m32-a2a10-only"
	)
	// translated waits until the session router has logged translating method into to for an
	// upstream in this namespace: the proof a call went through translation, not around it.
	translated := func(method, to string) {
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deploy/agentidp-gateway-extproc", "--since=10m"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(MatchRegexp(`translating A2A [0-9.]+ ` + regexp.QuoteMeta(method) + ` to ` + regexp.QuoteMeta(to) + ` for http://[^ ]*` + testNamespace))
		}, 30*time.Second, 3*time.Second).Should(Succeed())
	}

	// post sends one JSON-RPC body to agent through the gateway and returns the HTTP status and
	// the reply; streaming asks for server-sent events.
	post := func(agent, body string, streaming bool) (int, string) {
		accept := "application/json"
		if streaming {
			accept = "text/event-stream"
		}
		script := fmt.Sprintf(`curl -sS -N -m 120 -o /tmp/out -w '%%{http_code}' -X POST %s/a2a/%s/%s/ `+gatewayAuthShell()+` -H "Content-Type: application/json" -H "Accept: %s" -d '%s'; echo; cat /tmp/out`,
			gatewayEndpoint, testNamespace, agent, accept, body)
		var status int
		var out string
		Eventually(func(g Gomega) {
			result, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "sh", "-c", script))
			g.Expect(err).NotTo(HaveOccurred())
			lines := strings.SplitN(strings.TrimSpace(result), "\n", 2)
			g.Expect(lines).To(HaveLen(2), "want a status line and a body, got %q", result)
			_, err = fmt.Sscanf(lines[0], "%d", &status)
			g.Expect(err).NotTo(HaveOccurred())
			out = lines[1]
		}, 60*time.Second, 3*time.Second).Should(Succeed())
		return status, out
	}
	// converse sends body until the agent answers it (a cold sandbox or instance answers 503
	// while it starts) and returns the reply.
	converse := func(agent, body string, streaming bool) string {
		var out string
		Eventually(func(g Gomega) {
			status, reply := post(agent, body, streaming)
			g.Expect(status).To(Equal(200), reply)
			g.Expect(reply).NotTo(ContainSubstring(`"error"`))
			out = reply
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		return out
	}
	v1Send := func(method, contextID, text string) string {
		ctx := ""
		if contextID != "" {
			ctx = fmt.Sprintf(`"contextId":"%s",`, contextID)
		}
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":"v1","method":"%s","params":{"message":{"role":"ROLE_USER","messageId":"m-%d",%s"parts":[{"text":"%s"}]}}}`,
			method, time.Now().UnixNano(), ctx, text)
	}
	v03Send := func(contextID, text string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":"v03","method":"message/send","params":{"message":{"kind":"message","role":"user","messageId":"m-%d","contextId":"%s","parts":[{"kind":"text","text":"%s"}]}}}`,
			time.Now().UnixNano(), contextID, text)
	}
	// servedBy reads the pod harness-echo names in a reply's message metadata, in either shape.
	servedBy := func(reply string) string {
		var v struct {
			Result struct {
				Metadata map[string]any `json:"metadata"`
				Message  struct {
					Metadata map[string]any `json:"metadata"`
				} `json:"message"`
			} `json:"result"`
		}
		Expect(json.Unmarshal([]byte(reply), &v)).To(Succeed(), reply)
		if s, ok := v.Result.Message.Metadata["servedBy"].(string); ok {
			return s
		}
		s, _ := v.Result.Metadata["servedBy"].(string)
		return s
	}
	cardVersions := func(agent string) []string {
		endpoint := waitForGatewayEndpointM15(testNamespace, agent, gatewayEndpoint)
		var versions []string
		Eventually(func(g Gomega) {
			var card struct {
				SupportedInterfaces []struct {
					ProtocolVersion string `json:"protocolVersion"`
				} `json:"supportedInterfaces"`
			}
			g.Expect(json.Unmarshal([]byte(curlGatewayM15(testNamespace, endpoint+".well-known/agent-card.json", "")), &card)).To(Succeed())
			versions = nil
			for _, i := range card.SupportedInterfaces {
				versions = append(versions, i.ProtocolVersion)
			}
			g.Expect(versions).NotTo(BeEmpty())
		}, 90*time.Second, 5*time.Second).Should(Succeed())
		return versions
	}
	sessionFor := func(contextID string) string {
		var name string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions", "-o",
				fmt.Sprintf(`jsonpath={range .items[?(@.spec.contextId=="%s")]}{.metadata.name}{end}`, contextID)))
			g.Expect(err).NotTo(HaveOccurred())
			name = strings.TrimSpace(out)
			g.Expect(name).NotTo(BeEmpty())
		}, 60*time.Second, 2*time.Second).Should(Succeed())
		return name
	}
	agent := func(name, harness string) string {
		return fmt.Sprintf(`---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %s, namespace: %s}
spec:
%s  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m32-key}
`, name, testNamespace, harness)
	}

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "get", "crd", "agenttemplates.api.kagent.dev"))
		kagentV1 = err == nil
		onboardNamespaceForKagent(testNamespace, "")
		echo := e2eImage("harness-echo")
		// Classes for an image that answers one A2A version (harness-echo answers both; the
		// router, told otherwise, translates, and says so in its log).
		for _, c := range []struct{ name, versions string }{{legacyClass, `["0.3"]`}, {v1OnlyClass, `["1.0"]`}} {
			applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: HarnessClass
metadata: {name: %s}
spec:
  description: harness-echo, declared as answering A2A %s only
  image: {repository: %s, tag: %s}
  capabilities: {a2aVersions: %s}
`, c.name, c.versions, strings.Split(echo, ":")[0], strings.Split(echo, ":")[1], c.versions))
		}
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m32-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: default-guardrails, namespace: %[1]s}
spec: {dlp: {pii: false, secrets: true, action: redact}}
---
apiVersion: v1
kind: Pod
metadata: {name: %[2]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]}
`, testNamespace, curlPodNameM15) +
			agent("sandboxed", "  harness:\n    type: Custom\n    image: "+echo+"\n  sandbox: {enabled: true}\n") +
			agent("per-session", "  harness:\n    type: Custom\n    image: "+echo+"\n  sandbox: {enabled: true, scope: session, ttlSeconds: 600}\n") +
			agent("declarative", "  harness:\n    type: Declarative\n    systemMessage: \"Answer briefly.\"\n") +
			agent("legacy", "  harness:\n    type: "+legacyClass+"\n  sandbox: {enabled: true}\n") +
			agent("legacy-per-session", "  harness:\n    type: "+legacyClass+"\n  sandbox: {enabled: true, scope: session, ttlSeconds: 600}\n") +
			agent("v1-only", "  harness:\n    type: "+v1OnlyClass+"\n  sandbox: {enabled: true}\n"))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "harnessclass", legacyClass, v1OnlyClass, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagents,agentsessions,pods", "-o", "wide"))
			router, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deploy/agentidp-gateway-extproc", "--tail=60"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nrouter logs:\n%s\n", out, router)
		}
	})

	It("a sandboxed harness answers a v1.0 client and a v0.3 one, and its card lists both", func() {
		Expect(cardVersions("sandboxed")).To(Equal([]string{"1.0", "0.3"}))

		reply := converse("sandboxed", v1Send("SendMessage", "", "hello v1"), false)
		Expect(reply).To(ContainSubstring(`"role":"ROLE_AGENT"`))
		Expect(reply).To(ContainSubstring(`mockllm-echo: hello v1`))
		Expect(reply).To(MatchRegexp(`"result":\{"message":`), "a v1.0 result wraps the message")

		reply = converse("sandboxed", v03Send("m32-plain", "hello v0.3"), false)
		Expect(reply).To(ContainSubstring(`"kind":"message"`))
		Expect(reply).To(ContainSubstring(`mockllm-echo: hello v0.3`))

		stream := converse("sandboxed", v1Send("SendStreamingMessage", "", "stream v1"), true)
		Expect(stream).To(ContainSubstring("data: {"), "server-sent events")
		Expect(stream).To(ContainSubstring(`"message":{`))
		Expect(stream).To(ContainSubstring(`mockllm-echo: stream v1`))
	})

	It("a session-scoped conversation stays on one sandbox across v1.0 and v0.3 turns, and task calls find their session", func() {
		Expect(cardVersions("per-session")).To(Equal([]string{"1.0", "0.3"}))
		const contextID = "m32-conversation"
		first := converse("per-session", v1Send("SendMessage", contextID, "turn one"), false)
		Expect(first).To(ContainSubstring(`"contextId":"` + contextID + `"`))
		second := converse("per-session", v03Send(contextID, "turn two"), false)
		Expect(servedBy(second)).To(Equal(servedBy(first)), "one conversation, one sandbox, whichever version each turn used")

		By("a task id the router did not hand out is not found, without a sandbox")
		_, out := post("per-session", `{"jsonrpc":"2.0","id":"t","method":"GetTask","params":{"id":"a-bare-task-id"}}`, false)
		Expect(out).To(ContainSubstring(`"code":-32001`))
		Expect(out).To(ContainSubstring("a task id of this agent"))

		By("a scoped id reaches its session's sandbox, which answers for its own tasks")
		session := sessionFor(contextID)
		_, out = post("per-session", fmt.Sprintf(`{"jsonrpc":"2.0","id":"t","method":"GetTask","params":{"id":"agentidp:%s:no-such-task"}}`, session), false)
		Expect(out).To(ContainSubstring(`"code":-32001`))
		Expect(out).NotTo(ContainSubstring("a task id of this agent"), "the harness answered, not the router: %s", out)
		Expect(out).NotTo(ContainSubstring("no conversation"), out)

		By("a scoped id naming a conversation that does not exist is not found at once")
		_, out = post("per-session", `{"jsonrpc":"2.0","id":"t","method":"GetTask","params":{"id":"agentidp:per-session-nosuch:t"}}`, false)
		Expect(out).To(ContainSubstring(`"code":-32001`))
		Expect(out).To(ContainSubstring("no conversation"))
	})

	It("a harness whose class declares one A2A version is served in both: the router translates the other", func() {
		for _, a := range []string{"legacy", "v1-only"} {
			Expect(cardVersions(a)).To(Equal([]string{"1.0", "0.3"}), a)
		}
		By("A2A 1.0 clients of a v0.3 harness: send and stream, translated")
		reply := converse("legacy", v1Send("SendMessage", "m32-legacy", "legacy v1"), false)
		Expect(reply).To(ContainSubstring(`"role":"ROLE_AGENT"`))
		Expect(reply).To(ContainSubstring("mockllm-echo: legacy v1"))
		Expect(reply).To(ContainSubstring(`"contextId":"m32-legacy"`))
		translated("SendMessage", "0.3")
		stream := converse("legacy", v1Send("SendStreamingMessage", "", "legacy stream"), true)
		Expect(stream).To(ContainSubstring("data: {"))
		Expect(stream).To(ContainSubstring("mockllm-echo: legacy stream"))
		translated("SendStreamingMessage", "0.3")
		Expect(converse("legacy", v03Send("m32-legacy", "legacy v03"), false)).To(ContainSubstring("mockllm-echo: legacy v03"),
			"its own version passes untranslated")

		By("A2A 0.3 clients of a v1.0 harness, translated")
		reply = converse("v1-only", v03Send("m32-modern", "modern v03"), false)
		Expect(reply).To(ContainSubstring(`"kind":"message"`))
		Expect(reply).To(ContainSubstring("mockllm-echo: modern v03"))
		translated("message/send", "1.0")

		By("a session-scoped v0.3 harness: one conversation, one sandbox, across a translated turn and a native one")
		first := converse("legacy-per-session", v1Send("SendMessage", "m32-legacy-conv", "turn one"), false)
		second := converse("legacy-per-session", v03Send("m32-legacy-conv", "turn two"), false)
		Expect(servedBy(second)).To(Equal(servedBy(first)))
	})

	It("a Declarative agent answers v1.0 (kagent 1.0's bridge, or kagent 0.10's server translated), and on kagent 1.0 its task is found again by its scoped id", func() {
		Expect(cardVersions("declarative")).To(Equal([]string{"1.0", "0.3"}))
		if !kagentV1 {
			By("kagent 0.10 answers Declarative agents with its own v0.3 server; the router translates A2A 1.0 for it")
			reply := converse("declarative", v1Send("SendMessage", "m32-declarative", "hello kagent"), false)
			Expect(reply).To(ContainSubstring("mockllm-echo: hello kagent"))
			Expect(reply).To(MatchRegexp(`"result":\{"(message|task)":`))
			translated("SendMessage", "0.3")
			stream := converse("declarative", v1Send("SendStreamingMessage", "m32-declarative", "stream kagent"), true)
			Expect(stream).To(ContainSubstring("data: {"))
			Expect(stream).To(ContainSubstring("mockllm-echo: stream kagent"))
			Expect(converse("declarative", v03Send("m32-declarative", "plain v03"), false)).To(ContainSubstring("mockllm-echo: plain v03"))
			return
		}
		reply := converse("declarative", v1Send("SendMessage", "m32-declarative", "hello kagent"), false)
		Expect(reply).To(ContainSubstring("mockllm-echo: hello kagent"))
		var sent struct {
			Result struct {
				Task struct {
					ID        string `json:"id"`
					ContextID string `json:"contextId"`
				} `json:"task"`
			} `json:"result"`
		}
		Expect(json.Unmarshal([]byte(reply), &sent)).To(Succeed(), reply)
		Expect(sent.Result.Task.ID).To(HavePrefix("agentidp:"), "kagent answers with a task, its id scoped to the session: %s", reply)
		Expect(sent.Result.Task.ContextID).To(Equal("m32-declarative"), "the conversation's contextId, not the instance's")

		task := converse("declarative", fmt.Sprintf(`{"jsonrpc":"2.0","id":"g","method":"GetTask","params":{"id":"%s"}}`, sent.Result.Task.ID), false)
		Expect(task).To(ContainSubstring(`"id":"` + sent.Result.Task.ID + `"`))
		Expect(task).To(ContainSubstring("TASK_STATE_COMPLETED"))

		stream := converse("declarative", v1Send("SendStreamingMessage", "m32-declarative", "stream kagent"), true)
		Expect(stream).To(ContainSubstring("data: {"), "server-sent events")
		Expect(stream).To(ContainSubstring("mockllm-echo: stream kagent"))
		Expect(stream).To(ContainSubstring("TASK_STATE_COMPLETED"))
	})
})
