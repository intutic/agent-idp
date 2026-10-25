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

// M47 [nightly]: the ACP-family CLIs keep a conversation through the gateway. OpenCode (an npm
// CLI on the ACP family's base image) and Hermes (a Python one, on its own) each answer two turns
// in one conversation, then a turn cancelled while mockllm holds it ends canceled, and the
// conversation's next turn still completes: the agent process kept per conversation lives
// between turns and through a cancel (ARC-14b's and ARC-15's round trip in a cluster, where M25b
// asserts only the contract's MUSTs). Tool calls through the gateway are M31b's.
var _ = Describe("M47: ACP-family CLIs [nightly] (a conversation's turns, a cancel and the turn after it, through the gateway)", Ordered, func() {
	const (
		testNamespace   = "e2e-m47"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)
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
		Artifacts []struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"artifacts"`
	}
	post := func(agent, body string) (int, string) {
		return gatewayRPC(gatewayEndpoint, testNamespace, agent, body, false)
	}
	start := func(agent, contextID, text string) task {
		var t task
		Eventually(func(g Gomega) {
			status, reply := post(agent, fmt.Sprintf(`{"jsonrpc":"2.0","id":"nb","method":"message/send","params":{"configuration":{"blocking":false},`+
				`"message":{"kind":"message","role":"user","messageId":"m-%d","contextId":"%s","parts":[{"kind":"text","text":"%s"}]}}}`,
				time.Now().UnixNano(), contextID, text))
			g.Expect(status).To(Equal(200), reply)
			var v struct {
				Result task `json:"result"`
			}
			g.Expect(json.Unmarshal([]byte(reply), &v)).To(Succeed(), reply)
			g.Expect(v.Result.ID).NotTo(BeEmpty(), reply)
			t = v.Result
		}, 10*time.Minute, 10*time.Second).Should(Succeed())
		return t
	}
	await := func(agent, taskID, state string, within time.Duration) task {
		var t task
		Eventually(func(g Gomega) {
			status, reply := post(agent, fmt.Sprintf(`{"jsonrpc":"2.0","id":"g","method":"tasks/get","params":{"id":"%s"}}`, taskID))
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
	text := func(t task) string {
		var b strings.Builder
		for _, a := range t.Artifacts {
			for _, p := range a.Parts {
				b.WriteString(p.Text)
			}
		}
		for _, p := range t.Status.Message.Parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")
		manifest := fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m47-key, namespace: %[1]s}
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
`, testNamespace, curlPodNameM15)
		for _, a := range []struct{ name, harnessType string }{{"opencode", "OpenCode"}, {"hermes", "Hermes"}} {
			manifest += fmt.Sprintf(`---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %s, namespace: %s}
spec:
  harness: {type: %s}
  sandbox: {enabled: true, scope: session, ttlSeconds: 1800}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m47-key}
`, a.name, testNamespace, a.harnessType)
		}
		applyManifestM15(manifest)
		// gatewayRPC calls the gateway from this pod, as a client in the tenant's namespace.
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagents,agentsessions,pods", "-o", "wide"))
			harness, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "logs", "-l", "agents.x-k8s.io/claim-uid",
				"--all-containers", "--tail=60", "--prefix"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nharness logs:\n%s\n", out, harness)
		}
	})

	// A slow marker of its own per agent: mockllm keys a held turn on the marker (LiteLLM does not
	// pass the session header on), so a shared one is one deadline across specs.
	for _, a := range []struct{ name, slow string }{{"opencode", "mockllm-slow-147"}, {"hermes", "mockllm-slow-148"}} {
		It(a.name+": two turns, a cancelled one, and the turn after it, in one conversation", func() {
			contextID := fmt.Sprintf("m47-%s-%d", a.name, time.Now().Unix())
			for _, say := range []string{"first turn here", "second turn here"} {
				done := await(a.name, start(a.name, contextID, say).ID, "completed", 10*time.Minute)
				Expect(text(done)).To(ContainSubstring("mockllm-echo:"), "the agent answered from the platform's model")
				Expect(text(done)).To(ContainSubstring(say))
			}
			held := start(a.name, contextID, "hold this turn "+a.slow)
			await(a.name, held.ID, "working", 2*time.Minute)
			status, reply := post(a.name, fmt.Sprintf(`{"jsonrpc":"2.0","id":"c","method":"tasks/cancel","params":{"id":"%s"}}`, held.ID))
			Expect(status).To(Equal(200), reply)
			Expect(reply).To(ContainSubstring(`"result"`), reply)
			await(a.name, held.ID, "canceled", 2*time.Minute)
			after := await(a.name, start(a.name, contextID, "after the cancel").ID, "completed", 10*time.Minute)
			Expect(text(after)).To(ContainSubstring("after the cancel"), "the conversation goes on after a cancel")
		})
	}
})
