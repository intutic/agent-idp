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

// M43 [nightly]: TrueForge's own tool approvals, as the task's caller's. A TrueForge agent whose
// class asks for approval of every tool (TRUEFORGE_REQUIRE_APPROVAL=@all) and is bound to
// mock-mcp's echo tool: a turn that wants the tool stops, input-required, its status naming the
// tool call (agentidp.input); the caller's approval on the task lets the call run and the turn
// answer from its result; a denial ends the turn without it.
var _ = Describe("M43: TrueForge tool approvals [nightly] (the harness asks the task's caller, who answers on the task)", Ordered, func() {
	const (
		ns              = "e2e-m43"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		agent           = "forge"
	)
	type taskDoc struct {
		ID     string `json:"id"`
		Status struct {
			State   string `json:"state"`
			Message struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
				Metadata map[string]any `json:"metadata"`
			} `json:"message"`
		} `json:"status"`
		Artifacts []struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"artifacts"`
	}
	rpc := func(body string) (int, string) { return gatewayRPC(gatewayEndpoint, ns, agent, body, false) }
	get := func(id string) (taskDoc, string) {
		_, reply := rpc(fmt.Sprintf(`{"jsonrpc":"2.0","id":"g","method":"tasks/get","params":{"id":"%s"}}`, id))
		var v struct {
			Result taskDoc `json:"result"`
		}
		_ = json.Unmarshal([]byte(reply), &v)
		return v.Result, reply
	}
	contextID := fmt.Sprintf("m43-%d", time.Now().Unix())
	ask := func() (string, map[string]any) {
		var id string
		Eventually(func(g Gomega) {
			status, reply := rpc(fmt.Sprintf(`{"jsonrpc":"2.0","id":"s","method":"message/send","params":{"configuration":{"blocking":false},`+
				`"message":{"kind":"message","role":"user","messageId":"m-%d","contextId":"%s","parts":[{"kind":"text","text":"what does the tool say"}]}}}`,
				time.Now().UnixNano(), contextID))
			g.Expect(status).To(Equal(200), reply)
			var v struct {
				Result taskDoc `json:"result"`
			}
			g.Expect(json.Unmarshal([]byte(reply), &v)).To(Succeed(), reply)
			g.Expect(v.Result.ID).NotTo(BeEmpty(), reply)
			id = v.Result.ID
		}, 10*time.Minute, 10*time.Second).Should(Succeed())
		var question map[string]any
		Eventually(func(g Gomega) {
			t, reply := get(id)
			g.Expect(t.Status.State).To(Equal("input-required"), reply)
			question, _ = t.Status.Message.Metadata["agentidp.input"].(map[string]any)
			g.Expect(question).NotTo(BeNil(), reply)
		}, 10*time.Minute, 10*time.Second).Should(Succeed())
		return id, question
	}
	answer := func(id, verdict string) {
		status, reply := rpc(fmt.Sprintf(`{"jsonrpc":"2.0","id":"a","method":"message/send","params":{"message":{"kind":"message","role":"user",`+
			`"messageId":"a-%d","taskId":"%s","contextId":"%s","parts":[{"kind":"data","data":{"agentidp.input":{"verdict":"%s","reason":"not today"}}}]}}}`,
			time.Now().UnixNano(), id, contextID, verdict))
		Expect(status).To(Equal(200), reply)
		Expect(reply).NotTo(ContainSubstring(`"error"`))
	}
	ended := func(id string) taskDoc {
		var t taskDoc
		Eventually(func(g Gomega) {
			var reply string
			t, reply = get(id)
			g.Expect(t.Status.State).To(Equal("completed"), reply)
		}, 10*time.Minute, 10*time.Second).Should(Succeed())
		return t
	}
	text := func(t taskDoc) string {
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
		m31Setup(ns)
		harness := "    type: TrueForge\n    env: [{name: TRUEFORGE_REQUIRE_APPROVAL, value: \"@all\"}]"
		manifest := strings.Replace(m31AgentWithTool(ns, agent, harness, "mcp"), "  sandbox: {enabled: true}", "  sandbox: {enabled: true, scope: session, ttlSeconds: 1800}", 1)
		applyManifestM15(manifest)
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "toolbinding", agent+"-binding",
				"-o", `jsonpath={.status.conditions[?(@.type=="Bound")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True"))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})
	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
	})
	AfterEach(func() { m31DumpOnFailure(ns) })

	It("asks the caller before the tool runs, and answers from its result once approved", func() {
		id, question := ask()
		calls, _ := question["toolCalls"].([]any)
		Expect(calls).NotTo(BeEmpty(), "the question names the tool call: %v", question)
		answer(id, "approve")
		Expect(text(ended(id))).To(ContainSubstring("mock-mcp-echo: "), "the approved call ran, and the turn answered from it")
	})

	It("ends the turn without the tool when the caller denies it", func() {
		id, _ := ask()
		answer(id, "deny")
		Expect(text(ended(id))).NotTo(ContainSubstring("mock-mcp-echo: "))
	})
})
