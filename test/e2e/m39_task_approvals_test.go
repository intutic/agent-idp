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

// M39: a model call held for approval inside a task (Agent Runtime Contract 0.3, §3a). A
// session-scoped harness-chat agent under a GuardrailPolicy that holds any call carrying a
// secret: the task is input-required and its status names the ApprovalRequest it waits on (and
// a status step, and metadata "agentidp.approvals"). The task's caller, a service account, sends
// its verdict on the task: refused while it has no right to decide, recorded as its own decision
// once it has, and the held call goes through, after the old 30-second cap, and the task
// completes. A denial made out of band fails it. One ApprovalRequest per hold.
var _ = Describe("M39: approvals inside tasks (a held model call shows on its task, waits past the old 30s cap for its approver, and resumes or fails with the decision)", Ordered, func() {
	const (
		testNamespace   = "e2e-m39"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		secretPrompt    = "deploy with glpat-ABCDEFGHIJKLMNOPQRST"
	)

	post := func(agent, body string) (int, string) {
		return gatewayRPC(gatewayEndpoint, testNamespace, agent, body, false)
	}
	contexts := map[string]string{}
	contextOf := func(agent string) string {
		if contexts[agent] == "" {
			contexts[agent] = fmt.Sprintf("m39-%s-%d", agent, time.Now().Unix())
		}
		return contexts[agent]
	}
	// verdict sends the caller's verdict on the task, as a data part, and answers the reply.
	verdict := func(agent, id, name, v string) string {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"v","method":"message/send","params":{"message":{"kind":"message","role":"user","messageId":"v-%d",`+
			`"taskId":"%s","contextId":"%s","parts":[{"kind":"data","data":{"agentidp.approval":{"namespace":"%s","name":"%s","verdict":"%s"}}}]}}}`,
			time.Now().UnixNano(), id, contextOf(agent), testNamespace, name, v)
		status, reply := post(agent, body)
		Expect(status).To(Equal(200), reply)
		return reply
	}
	type taskDoc struct {
		ID     string `json:"id"`
		Status struct {
			State   string `json:"state"`
			Message struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"message"`
		} `json:"status"`
		Metadata map[string]any `json:"metadata"`
	}
	getTask := func(agent, id string) (taskDoc, string) {
		status, reply := post(agent, fmt.Sprintf(`{"jsonrpc":"2.0","id":"g","method":"tasks/get","params":{"id":"%s"}}`, id))
		Expect(status).To(Equal(200), reply)
		var v struct {
			Result taskDoc `json:"result"`
		}
		Expect(json.Unmarshal([]byte(reply), &v)).To(Succeed(), reply)
		return v.Result, reply
	}
	start := func(agent string) string {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"nb","method":"message/send","params":{"configuration":{"blocking":false},"message":{"kind":"message","role":"user","messageId":"m-%d","contextId":"%s","parts":[{"kind":"text","text":"%s"}]}}}`,
			time.Now().UnixNano(), contextOf(agent), secretPrompt)
		var id string
		Eventually(func(g Gomega) {
			status, reply := post(agent, body)
			g.Expect(status).To(Equal(200), reply)
			var v struct {
				Result taskDoc `json:"result"`
			}
			g.Expect(json.Unmarshal([]byte(reply), &v)).To(Succeed(), reply)
			g.Expect(v.Result.ID).NotTo(BeEmpty(), reply)
			id = v.Result.ID
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		return id
	}
	// waitsOnApproval waits until the task says it waits on an ApprovalRequest, and returns its name.
	waitsOnApproval := func(agent, id string) string {
		var name string
		Eventually(func(g Gomega) {
			t, reply := getTask(agent, id)
			g.Expect(t.Status.State).To(Equal("input-required"), "a held task waits for its approver: %s", reply)
			pending, _ := t.Metadata["agentidp.approvals"].([]any)
			g.Expect(pending).To(HaveLen(1), reply)
			name, _ = pending[0].(map[string]any)["name"].(string)
			g.Expect(name).NotTo(BeEmpty())
			g.Expect(reply).To(ContainSubstring("waiting for approval " + testNamespace + "/" + name))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
		return name
	}
	decide := func(name, verdict string) {
		patch := fmt.Sprintf(`[{"op":"add","path":"/status/decisions","value":[{"by":"kubernetes-admin","verdict":%q,"decidedAt":"%s"}]}]`,
			verdict, time.Now().UTC().Format(time.RFC3339))
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "approvalrequest", name,
			"--subresource=status", "--type=json", "--patch", patch))
		Expect(err).NotTo(HaveOccurred())
	}
	awaitEnd := func(agent, id, state string) taskDoc {
		var t taskDoc
		Eventually(func(g Gomega) {
			var reply string
			t, reply = getTask(agent, id)
			g.Expect(t.Status.State).To(Equal(state), reply)
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
		return t
	}
	requestsFor := func(agent string) []string {
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "approvalrequest",
			"-o", fmt.Sprintf(`jsonpath={range .items[?(@.spec.agentRef=="%s")]}{.metadata.name}{"\n"}{end}`, agent)))
		Expect(err).NotTo(HaveOccurred())
		return strings.Fields(out)
	}

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")
		chat := e2eImage("harness-chat")
		agent := func(name string) string {
			return fmt.Sprintf(`---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %s, namespace: %s}
spec:
  harness: {type: Custom, image: %s}
  sandbox: {enabled: true, scope: session, ttlSeconds: 600}
  guardrails: {policyRef: hold-secrets}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m39-key}
`, name, testNamespace, chat)
		}
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m39-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: hold-secrets, namespace: %[1]s}
spec: {dlp: {secrets: true, action: approve}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ApprovalPolicy
metadata: {name: hold-secrets, namespace: %[1]s}
spec:
  match: {riskClasses: ["dlp.gitlab-token"]}
  minApprovals: 1
  ttlSeconds: 600
---
apiVersion: v1
kind: Pod
metadata: {name: %[2]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]}
`, testNamespace, curlPodNameM15) + agent("approved") + agent("denied"))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagents,agentsessions,approvalrequests,pods", "-o", "wide"))
			guardian, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "logs", "-l", "agents.x-k8s.io/claim-uid", "-c", "guardian", "--tail=40", "--prefix"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nguardian logs:\n%s\n", out, guardian)
		}
	})

	It("an approval given after the old 30s cap lets the held call through, and the task completes", func() {
		id := start("approved")
		name := waitsOnApproval("approved", id)
		By("the caller's verdict is refused while it may not decide approvals here")
		Expect(verdict("approved", id, name, "approve")).To(ContainSubstring("may not decide approvals in " + testNamespace))
		By("leaving it undecided past 30 seconds: the hold lasts as long as its request's 600s TTL")
		Consistently(func(g Gomega) {
			t, reply := getTask("approved", id)
			g.Expect(t.Status.State).To(Equal("input-required"), reply)
		}, 45*time.Second, 5*time.Second).Should(Succeed())
		By("given the right, the caller's verdict on the task is its own decision")
		applyManifestM15(fmt.Sprintf(`
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: m39-approver, namespace: %[1]s}
rules: [{apiGroups: [platform.agentidp.io], resources: [approvalrequests/status], verbs: [update]}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: m39-approver, namespace: %[1]s}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: m39-approver}
subjects: [{kind: ServiceAccount, name: %[2]s, namespace: %[3]s}]
`, testNamespace, gatewayCaller, gatewayCallerNamespace))
		var reply string
		Eventually(func() string { reply = verdict("approved", id, name, "approve"); return reply }, time.Minute, 5*time.Second).
			Should(ContainSubstring("is recorded"))
		Expect(reply).To(ContainSubstring(`"input-required"`))
		by, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "approvalrequest", name, "-o", "jsonpath={.status.decisions[0].by}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(by).To(Equal("system:serviceaccount:" + gatewayCallerNamespace + ":" + gatewayCaller))
		done := awaitEnd("approved", id, "completed")
		Expect(done.Metadata).NotTo(HaveKey("agentidp.approvals"))
		Expect(requestsFor("approved")).To(HaveLen(1), "one hold, one ApprovalRequest")
	})

	It("a denial fails the task", func() {
		id := start("denied")
		name := waitsOnApproval("denied", id)
		decide(name, "Deny")
		failed := awaitEnd("denied", id, "failed")
		var text strings.Builder
		for _, p := range failed.Status.Message.Parts {
			text.WriteString(p.Text)
		}
		Expect(text.String()).To(ContainSubstring("denied"))
	})
})
