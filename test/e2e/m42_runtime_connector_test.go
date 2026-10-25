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

// The chart's mock-multica (values testDoubles.mockMultica), as M42 and M42b reach it.
const (
	mockMulticaURL       = "http://mock-multica.agentidp-system.svc.cluster.local:8080"
	mockMulticaToken     = "mul_e2e-mock-multica-token-not-real"
	mockMulticaWorkspace = "e2e-workspace"
)

// multicaTask is what mock-multica holds for a task: what the runtime reported.
type multicaTask struct {
	ID          string           `json:"id"`
	Status      string           `json:"status"`
	Started     bool             `json:"started"`
	Session     map[string]any   `json:"session"`
	Progress    []map[string]any `json:"progress"`
	Messages    []map[string]any `json:"messages"`
	Usage       []map[string]any `json:"usage"`
	Output      string           `json:"output"`
	Error       string           `json:"error"`
	FailReason  string           `json:"failure_reason"`
	CancelAcked bool             `json:"cancel_acked"`
	Late        []string         `json:"late"`
}

// multicaMock drives mock-multica from the namespace's curl probe.
type multicaMock struct{ ns, probe string }

func (m multicaMock) curl(g Gomega, method, path, body string) string {
	cmd := fmt.Sprintf(`curl -sS -m 10 -X %s '%s%s'`, method, mockMulticaURL, path)
	if body != "" {
		cmd += ` -H 'Content-Type: application/json' -d '` + body + `'`
	}
	out, err := utils.Run(exec.Command("kubectl", "-n", m.ns, "exec", m.probe, "--", "sh", "-c", cmd))
	g.Expect(err).NotTo(HaveOccurred(), out)
	return out
}

// queue queues a task for runtime and answers its id and its issue's.
func (m multicaMock) queue(runtime, title, description string) (taskID, issueID string) {
	Eventually(func(g Gomega) {
		body, _ := json.Marshal(map[string]string{"runtime": runtime, "title": title, "description": description,
			"instructions": "Answer in one line."})
		out := m.curl(g, "POST", "/mock/tasks", string(body))
		var v struct {
			TaskID  string `json:"task_id"`
			IssueID string `json:"issue_id"`
		}
		g.Expect(json.Unmarshal([]byte(out), &v)).To(Succeed(), out)
		g.Expect(v.TaskID).NotTo(BeEmpty(), out)
		taskID, issueID = v.TaskID, v.IssueID
	}, 2*time.Minute, 5*time.Second).Should(Succeed())
	return taskID, issueID
}

func (m multicaMock) task(g Gomega, id string) multicaTask {
	out := m.curl(g, "GET", "/mock/tasks/"+id, "")
	var t multicaTask
	g.Expect(json.Unmarshal([]byte(out), &t)).To(Succeed(), out)
	return t
}

// awaitTask polls the task until check passes.
func (m multicaMock) awaitTask(id string, within time.Duration, check func(g Gomega, t multicaTask)) multicaTask {
	var t multicaTask
	Eventually(func(g Gomega) {
		t = m.task(g, id)
		check(g, t)
	}, within, 5*time.Second).Should(Succeed())
	return t
}

// runtimeConnectorManifest is the namespace's model key, its session-scoped harness-chat agent,
// the curl probe, the connector's credential and the RuntimeConnector itself.
func runtimeConnectorManifest(ns, probe string, harness string) string {
	return fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: mockllm-key, namespace: %[1]s}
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
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: coder, namespace: %[1]s}
spec:
  harness:
%[3]s
  sandbox: {enabled: true, scope: session, ttlSeconds: 600}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: mockllm-key}
---
apiVersion: v1
kind: Secret
metadata: {name: multica-token, namespace: %[1]s}
stringData: {token: %[4]s}
---
apiVersion: platform.agentidp.io/v1beta1
kind: RuntimeConnector
metadata: {name: board, namespace: %[1]s}
spec:
  type: Multica
  endpoint: %[5]s
  workspaceID: %[6]s
  credentialsSecretRef: multica-token
  runtimes:
  - {name: "Agent-IDP %[1]s", agentRef: coder}
`, ns, probe, harness, mockMulticaToken, mockMulticaURL, mockMulticaWorkspace)
}

// dumpRuntimeConnector logs what a failed spec needs.
func dumpRuntimeConnector(ns string) {
	objs, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "runtimeconnectors,managedagents,agentsessions,pods", "-o", "wide"))
	rc, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "runtimeconnector", "board", "-o", "yaml"))
	conn, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "deploy/board-connector", "--tail=80"))
	mock, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deploy/mock-multica", "--tail=40"))
	harness, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "-l", "agents.x-k8s.io/claim-uid", "--all-containers", "--tail=40", "--prefix"))
	_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nconnector:\n%s\nconnector logs:\n%s\nmock-multica logs:\n%s\nharness logs:\n%s\n", objs, rc, conn, mock, harness)
}

// M42: a RuntimeConnector serves Multica's runtime protocol (mock-multica, written from
// docs/ecosystem/multica-runtime-protocol.md) from a platform agent. The connector registers its
// runtime and heartbeats; a task it claims runs as a turn of a session-scoped harness-chat
// agent through the gateway, under the connector's own identity, its issue read with the task's
// token; the turn's answer comes back as messages and the task's output, its metered tokens as
// the task's usage; a task cancelled at Multica cancels the turn and is acknowledged. The
// credential reaches the connector from its Secret only. M42b (nightly) fails a task whose turn
// times out, and one the connector was running when it stopped.
var _ = Describe("M42: runtime connector (Multica's runtime protocol served by a platform agent, through the gateway)", Ordered, func() {
	const (
		ns    = "e2e-m42"
		probe = "e2e-m42-curl"
	)
	mock := multicaMock{ns: ns, probe: probe}
	runtimeName := "Agent-IDP " + ns

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(ns, "")
		applyManifestM15(runtimeConnectorManifest(ns, probe, "    type: Custom\n    image: "+e2eImage("harness-chat")))
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+probe, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			dumpRuntimeConnector(ns)
		}
	})

	It("registers its runtime, heartbeats, and reports both", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "runtimeconnector/board", "--for=condition=Ready", "--timeout=300s"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "runtimeconnector/board", "--for=condition=Registered", "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		id, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "runtimeconnector", "board", "-o", "jsonpath={.status.runtimes[0].id}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(id).NotTo(BeEmpty())
		Eventually(func(g Gomega) {
			var rts []struct {
				ID            string    `json:"id"`
				Name          string    `json:"name"`
				Type          string    `json:"type"`
				LastHeartbeat time.Time `json:"last_heartbeat"`
			}
			out := mock.curl(g, "GET", "/mock/runtimes", "")
			g.Expect(json.Unmarshal([]byte(out), &rts)).To(Succeed(), out)
			var found bool
			for _, rt := range rts {
				if rt.ID == id {
					found = true
					g.Expect(rt.Name).To(Equal(runtimeName))
					g.Expect(rt.Type).To(Equal("agentidp"))
					g.Expect(time.Since(rt.LastHeartbeat)).To(BeNumerically("<", 45*time.Second), "heartbeats every 15 s")
				}
			}
			g.Expect(found).To(BeTrue(), out)
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
		hb, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "runtimeconnector", "board", "-o", "jsonpath={.status.lastHeartbeat}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(hb).NotTo(BeEmpty())
	})

	It("takes its credential from the Secret only", func() {
		spec, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "deploy/board-connector", "-o", "json"))
		Expect(err).NotTo(HaveOccurred())
		Expect(spec).NotTo(ContainSubstring(mockMulticaToken))
		Expect(spec).To(ContainSubstring(`"secretKeyRef"`))
		pod, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "platform.agentidp.io/runtime-connector=board", "-o", "json"))
		Expect(err).NotTo(HaveOccurred())
		Expect(pod).NotTo(ContainSubstring(mockMulticaToken))
	})

	It("runs a claimed task as a turn of the agent and reports its answer, steps and usage", func() {
		taskID, issueID := mock.queue(runtimeName, "Fix the build", "hello multica")
		done := mock.awaitTask(taskID, 5*time.Minute, func(g Gomega, t multicaTask) {
			g.Expect(t.Status).To(Equal("completed"), "%+v", t)
		})
		Expect(done.Started).To(BeTrue())
		Expect(done.Output).To(ContainSubstring("mockllm-echo:"))
		Expect(done.Output).To(ContainSubstring("hello multica"), "the turn carried the issue's description, read with the task's token")
		Expect(done.Session["session_id"]).To(Equal("multica-" + issueID))
		var text strings.Builder
		for i, m := range done.Messages {
			Expect(m["seq"]).To(Equal(float64(i + 1)))
			Expect(m["type"]).To(Equal("text"))
			text.WriteString(m["content"].(string))
		}
		Expect(text.String()).To(Equal(done.Output), "the messages carry the answer")
		Expect(done.Error).To(BeEmpty())

		By("the turn ran in the issue's own session, opened by the connector's service account")
		sessions, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "agentsessions", "-o", "json"))
		Expect(err).NotTo(HaveOccurred())
		Expect(sessions).To(ContainSubstring(`"contextId": "multica-` + issueID + `"`))
		Expect(sessions).To(ContainSubstring("system:serviceaccount:" + ns + ":board-connector"))

		By("its metered tokens reach the task as usage, once the session's metering settles")
		withUsage := mock.awaitTask(taskID, 5*time.Minute, func(g Gomega, t multicaTask) {
			g.Expect(t.Usage).NotTo(BeEmpty())
		})
		u := withUsage.Usage[0]
		Expect(u["provider"]).To(Equal("agentidp"))
		Expect(u["model"]).To(Equal("mockllm"))
		Expect(u["input_tokens"]).To(BeNumerically(">", 0))
	})

	It("hands the agent its skills, the workspace's repositories and a follow-up comment, from two replicas", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "patch", "runtimeconnector", "board", "--type=merge", "-p", `{"spec":{"replicas":2}}`))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "deploy", "board-connector", "-o", "jsonpath={.status.availableReplicas}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("2"))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())

		var first struct {
			TaskID  string `json:"task_id"`
			IssueID string `json:"issue_id"`
		}
		Eventually(func(g Gomega) {
			body, _ := json.Marshal(map[string]any{"runtime": runtimeName, "title": "Use your skills", "description": "skills please",
				"repos": []any{map[string]any{"url": "https://example.com/acme/widgets"}},
				"agent": map[string]any{"custom_env": map[string]any{"OBS_VAR": "hi"},
					"skills": []any{map[string]any{"name": "release-notes", "content": "---\nname: release-notes\ndescription: Write release notes.\n---\nsteps"}}}})
			g.Expect(json.Unmarshal([]byte(mock.curl(g, "POST", "/mock/tasks", string(body))), &first)).To(Succeed())
			g.Expect(first.TaskID).NotTo(BeEmpty())
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
		done := mock.awaitTask(first.TaskID, 5*time.Minute, func(g Gomega, t multicaTask) { g.Expect(t.Status).To(Equal("completed"), "%+v", t) })
		Expect(done.Output).To(ContainSubstring("release-notes: Write release notes."), "the agent is told its skills")
		Expect(done.Output).To(ContainSubstring("https://example.com/acme/widgets"), "and the workspace's repositories")

		By("a comment on the issue is its next task, in the same conversation")
		var second struct {
			TaskID string `json:"task_id"`
		}
		Eventually(func(g Gomega) {
			body, _ := json.Marshal(map[string]any{"runtime": runtimeName, "issue_id": first.IssueID, "comment": "also update the changelog", "comment_author": "ann"})
			g.Expect(json.Unmarshal([]byte(mock.curl(g, "POST", "/mock/tasks", string(body))), &second)).To(Succeed())
			g.Expect(second.TaskID).NotTo(BeEmpty())
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
		again := mock.awaitTask(second.TaskID, 5*time.Minute, func(g Gomega, t multicaTask) { g.Expect(t.Status).To(Equal("completed"), "%+v", t) })
		Expect(again.Output).To(ContainSubstring("A new comment on the issue, from ann:"))
		Expect(again.Output).To(ContainSubstring("also update the changelog"))
		Expect(again.Session["session_id"]).To(Equal(done.Session["session_id"]), "a follow-up continues the issue's conversation")

		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "patch", "runtimeconnector", "board", "--type=merge", "-p", `{"spec":{"replicas":1}}`))
		Expect(err).NotTo(HaveOccurred())
	})

	It("refuses a runtime whose agent cannot serve it", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: shared, namespace: %[1]s}
spec:
  harness: {type: Custom, image: %[2]s}
  sandbox: {enabled: true}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: mockllm-key}
---
apiVersion: platform.agentidp.io/v1beta1
kind: RuntimeConnector
metadata: {name: refused, namespace: %[1]s}
spec:
  type: Multica
  endpoint: %[3]s
  workspaceID: %[4]s
  credentialsSecretRef: multica-token
  runtimes: [{name: refused, agentRef: shared}]
`, ns, e2eImage("harness-chat"), mockMulticaURL, mockMulticaWorkspace))
		out, err := utils.Run(cmd)
		Expect(err).To(HaveOccurred())
		Expect(out + err.Error()).To(ContainSubstring("needs sandbox.scope: session"))
	})

	It("cancels the turn of a task cancelled at Multica, and acknowledges the cancel", func() {
		taskID, _ := mock.queue(runtimeName, "Hold", "hold this turn mockllm-slow-124")
		mock.awaitTask(taskID, 3*time.Minute, func(g Gomega, t multicaTask) {
			g.Expect(t.Session).NotTo(BeEmpty(), "the turn has started")
		})
		Eventually(func(g Gomega) { mock.curl(g, "POST", "/mock/tasks/"+taskID+"/cancel", "") }, time.Minute, 5*time.Second).Should(Succeed())
		done := mock.awaitTask(taskID, 2*time.Minute, func(g Gomega, t multicaTask) {
			g.Expect(t.CancelAcked).To(BeTrue())
		})
		Expect(done.Output).To(BeEmpty())
		Expect(done.Error).To(BeEmpty(), "a cancelled task is acknowledged, neither completed nor failed")
		logs, err := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "deploy/board-connector"))
		Expect(err).NotTo(HaveOccurred())
		Expect(logs).To(ContainSubstring("task cancelled"))
	})
})
