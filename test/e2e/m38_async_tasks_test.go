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

// M38: turns are tasks (Agent Runtime Contract 0.3, §3a), through the gateway. The Python shim
// (harness-chat) and the Go SDK (harness-echo), each session-scoped: a send that asks not to wait
// answers a task, scoped to its session, which tasks/get reports completed and a resubscribe
// replays; a v1.0 stream follows the task's steps; a task cancelled while mockllm holds its turn
// ends canceled; and spec.harness.turnTimeoutSeconds fails a turn that runs past it. M38b
// (nightly) runs one turn for twenty minutes, twice the session's idle TTL, kept alive by the
// client's polling.
var _ = Describe("M38: async tasks (non-blocking sends, tasks/get, cancel, resubscribe and the turn timeout through the gateway, Python shim and Go SDK)", Ordered, func() {
	const (
		testNamespace   = "e2e-m38"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)

	// post sends one JSON-RPC body to agent through the gateway and returns the HTTP status and
	// the reply; streaming asks for server-sent events.
	post := func(agent, body string, streaming bool) (int, string) {
		return gatewayRPC(gatewayEndpoint, testNamespace, agent, body, streaming)
	}
	// call sends body until the agent answers it (a cold sandbox answers 503 while it starts).
	call := func(agent, body string, streaming bool) string {
		var out string
		Eventually(func(g Gomega) {
			status, reply := post(agent, body, streaming)
			g.Expect(status).To(Equal(200), reply)
			g.Expect(reply).NotTo(ContainSubstring(`"error"`))
			out = reply
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		return out
	}
	nonBlocking := func(contextID, text string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":"nb","method":"message/send","params":{"configuration":{"blocking":false},"message":{"kind":"message","role":"user","messageId":"m-%d","contextId":"%s","parts":[{"kind":"text","text":"%s"}]}}}`,
			time.Now().UnixNano(), contextID, text)
	}
	taskCall := func(method, taskID string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":"t","method":"%s","params":{"id":"%s"}}`, method, taskID)
	}
	type task struct {
		ID     string `json:"id"`
		Status struct {
			State   string `json:"state"`
			Message struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"message"`
		} `json:"status"`
	}
	parseTask := func(reply string) task {
		var v struct {
			Result task `json:"result"`
		}
		Expect(json.Unmarshal([]byte(reply), &v)).To(Succeed(), reply)
		return v.Result
	}
	statusText := func(t task) string {
		var b strings.Builder
		for _, p := range t.Status.Message.Parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}
	// startTask sends text without waiting and returns the task, whose id the router scoped.
	startTask := func(agent, contextID, text string) task {
		t := parseTask(call(agent, nonBlocking(contextID, text), false))
		Expect(t.ID).To(HavePrefix("agentidp:"), "a session-scoped agent's task id comes back scoped to its session")
		return t
	}
	// awaitState polls tasks/get through the gateway until the task is in state.
	awaitState := func(agent, taskID, state string, within time.Duration) task {
		var t task
		Eventually(func(g Gomega) {
			status, reply := post(agent, taskCall("tasks/get", taskID), false)
			g.Expect(status).To(Equal(200), reply)
			var v struct {
				Result task `json:"result"`
			}
			g.Expect(json.Unmarshal([]byte(reply), &v)).To(Succeed(), reply)
			t = v.Result
			g.Expect(t.Status.State).To(Equal(state), reply)
		}, within, 5*time.Second).Should(Succeed())
		return t
	}

	agent := func(name, harness string) string {
		return fmt.Sprintf(`---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %s, namespace: %s}
spec:
%s  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m38-key}
`, name, testNamespace, harness)
	}

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")
		chat, echo := e2eImage("harness-chat"), e2eImage("harness-echo")
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m38-key, namespace: %[1]s}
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
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"]}
`, testNamespace, curlPodNameM15) +
			agent("chat", "  harness:\n    type: Custom\n    image: "+chat+"\n  sandbox: {enabled: true, scope: session, ttlSeconds: 600}\n") +
			agent("echo", "  harness:\n    type: Custom\n    image: "+echo+"\n  sandbox: {enabled: true, scope: session, ttlSeconds: 600}\n") +
			agent("chat-timeout", "  harness:\n    type: Custom\n    image: "+chat+"\n    turnTimeoutSeconds: 5\n  sandbox: {enabled: true, scope: session, ttlSeconds: 600}\n") +
			agent("chat-idle", "  harness:\n    type: Custom\n    image: "+chat+"\n  sandbox: {enabled: true, scope: session, ttlSeconds: 180}\n"))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagents,agentsessions,pods", "-o", "wide"))
			router, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deploy/agentidp-gateway-extproc", "--tail=60"))
			harness, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "logs", "-l", "agents.x-k8s.io/claim-uid",
				"--all-containers", "--tail=40", "--prefix"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nrouter logs:\n%s\nharness logs:\n%s\n", out, router, harness)
		}
	})

	for _, name := range []string{"chat", "echo"} {
		It(name+": a send that asks not to wait answers a task, which tasks/get reports completed and a resubscribe replays", func() {
			contextID := fmt.Sprintf("m38-%s-async-%d", name, time.Now().Unix())
			t := startTask(name, contextID, "hello async")
			done := awaitState(name, t.ID, "completed", 3*time.Minute)
			Expect(statusText(done)).To(ContainSubstring("mockllm-echo: hello async"))

			replay := call(name, taskCall("tasks/resubscribe", t.ID), true)
			Expect(replay).To(ContainSubstring("data: {"), "server-sent events")
			Expect(replay).To(ContainSubstring(`"id":"`+t.ID+`"`), "the replay starts with the task, under the id the client was given")
			Expect(replay).To(MatchRegexp(`"final":\s*true`))
			Expect(replay).To(ContainSubstring(`"completed"`))
		})

		It(name+": a v1.0 stream follows the task to its end", func() {
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"s","method":"SendStreamingMessage","params":{"message":{"role":"ROLE_USER","messageId":"m-%d","contextId":"m38-%s-stream-%d","parts":[{"text":"hello stream"}]}}}`,
				time.Now().UnixNano(), name, time.Now().Unix())
			stream := call(name, body, true)
			Expect(stream).To(ContainSubstring(`"task":{`), "the stream opens with the task")
			Expect(stream).To(ContainSubstring(`"artifactUpdate"`), "the answer arrives as the task's reply artifact")
			Expect(stream).To(ContainSubstring("TASK_STATE_COMPLETED"))
			Expect(stream).To(ContainSubstring("mockllm-echo: hello stream"))
		})

		It(name+": a task cancelled while its turn runs ends canceled", func() {
			contextID := fmt.Sprintf("m38-%s-cancel-%d", name, time.Now().Unix())
			// A marker of its own per spec: mockllm keys a slow turn on the session header and
			// the marker, and LiteLLM does not pass the header on, so a shared marker is one
			// deadline across specs and the later one is answered at once.
			t := startTask(name, contextID, map[string]string{"chat": "hold this turn mockllm-slow-121", "echo": "hold this turn mockllm-slow-122"}[name])
			awaitState(name, t.ID, "working", 60*time.Second)
			cancel := call(name, taskCall("tasks/cancel", t.ID), false)
			Expect(cancel).To(ContainSubstring(`"result"`), cancel)
			awaitState(name, t.ID, "canceled", 30*time.Second)
		})
	}

	It("spec.harness.turnTimeoutSeconds reaches the harness and fails a turn that runs past it", func() {
		contextID := fmt.Sprintf("m38-timeout-%d", time.Now().Unix())
		t := startTask("chat-timeout", contextID, "outlast the timeout mockllm-slow-60")
		failed := awaitState("chat-timeout", t.ID, "failed", 60*time.Second)
		Expect(statusText(failed)).To(ContainSubstring("timeout"))
		// Sandbox pods carry agent-sandbox's labels only; the agent's SandboxTemplate carries ours.
		// Named in full: kagent 1.0 serves a sandboxtemplates resource of its own.
		env, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "sandboxtemplates.extensions.agents.x-k8s.io", "-l", "platform.agentidp.io/agent=chat-timeout",
			"-o", `jsonpath={.items[*].spec.podTemplate.spec.containers[*].env[?(@.name=="AGENTIDP_TURN_TIMEOUT_SECONDS")].value}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Fields(env)).To(ContainElement("5"))
	})

	It("a task no one watches keeps its session past the idle TTL, and its end is noticed", func() {
		contextID := fmt.Sprintf("m38-idle-%d", time.Now().Unix())
		t := startTask("chat-idle", contextID, "run unattended mockllm-slow-330")
		session := func(jsonpath string) string {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions", "-l", "platform.agentidp.io/agent=chat-idle",
				"-o", "jsonpath={.items[0]"+jsonpath+"}"))
			Expect(err).NotTo(HaveOccurred())
			return out
		}
		Eventually(func() string { return session(".status.activeTasks") }, 60*time.Second, 5*time.Second).Should(Equal("1"))

		By("nothing calls for longer than the 180 s idle window: the session stays")
		time.Sleep(240 * time.Second)
		Expect(session(".status.endedAt")).To(BeEmpty(), "a running task is activity")
		Expect(session(".status.activeTasks")).To(Equal("1"))

		By("the turn ends unwatched: the router's check notices, and the session is idle again")
		Eventually(func() string { return session(".metadata.annotations.platform\\.agentidp\\.io/active-tasks") }, 4*time.Minute, 10*time.Second).Should(BeEmpty())
		Eventually(func() string { return session(".status.activeTasks") }, 90*time.Second, 5*time.Second).Should(BeEmpty())
		done := awaitState("chat-idle", t.ID, "completed", 30*time.Second)
		Expect(statusText(done)).To(ContainSubstring("mockllm-echo: run unattended"))
	})

	It("M38b [nightly]: a twenty-minute turn completes, its session kept alive past its idle TTL by the client's polling", func() {
		contextID := fmt.Sprintf("m38b-long-%d", time.Now().Unix())
		t := startTask("chat", contextID, "a long turn mockllm-slow-1200")
		done := awaitState("chat", t.ID, "completed", 26*time.Minute)
		Expect(statusText(done)).To(ContainSubstring("mockllm-echo: a long turn"))
	})
})
