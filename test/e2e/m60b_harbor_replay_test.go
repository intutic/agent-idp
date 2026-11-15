//go:build e2e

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

// M60b: Harbor evaluates a ManagedAgent by Replay. The runner reads a ClaudeCode agent, mints a
// budgeted key for the run (an External run identity with the agent's model), and Harbor installs
// Claude Code in each trial's Native sandbox (Root, internet egress, the gateway) and runs it on
// that key through the gateway. mockllm answers the task's instruction with a shell call that does
// the task, so a reward of 1 means model → CLI tool call in the sandbox → verifier, end to end; the
// run identity, its key and every sandbox are gone afterwards.
var _ = Describe("M60b: Harbor evaluates a ManagedAgent by Replay", Ordered, func() {
	const (
		ns     = "e2e-m60b"
		tenant = "e2e-m60b"
	)

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM15(fmt.Sprintf(`
---
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata: {name: %[2]s}
spec: {}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: harbor, namespace: %[1]s}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: harbor-editor, namespace: %[1]s}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: agentidp-editor}
subjects: [{kind: ServiceAccount, name: harbor, namespace: %[1]s}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: harbor-secrets, namespace: %[1]s}
rules: [{apiGroups: [""], resources: [secrets], verbs: [get]}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: harbor-secrets, namespace: %[1]s}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: harbor-secrets}
subjects: [{kind: ServiceAccount, name: harbor, namespace: %[1]s}]
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: evals, namespace: %[1]s}
spec:
  flavor: Native
  image: docker.io/library/python:3.12-slim-bookworm
  native: {user: Root, egress: Internet, gateway: true, images: ["docker.io/library/python:"]}
  resources: {requests: {cpu: 250m, memory: 512Mi}, limits: {cpu: "2", memory: 3Gi}}
  callers: [%[1]s]
  auth: {serviceAccounts: [{namespace: %[1]s, name: harbor}]}
  maxSandboxes: 1
  idleTTLSeconds: 1800
  tenantRef: %[2]s
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: coder, namespace: %[1]s}
spec:
  tenantRef: %[2]s
  harness:
    type: ClaudeCode
    systemMessage: You are the team's coding agent.
  model: {backend: ExternalAPI, provider: openai, model: mockllm}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: replay-greeting, namespace: %[1]s}
data:
  task.toml: |
    version = "1.0"
    [verifier]
    timeout_sec = 120.0
    [agent]
    timeout_sec = 600.0
    [environment]
    docker_image = "python:3.12-slim-bookworm"
  instruction.md: |
    Write the line hello from a sandbox to /app/greeting.txt.
    mockllm-call-shell: mkdir -p /app && echo 'hello from a sandbox' > /app/greeting.txt
  test.sh: |
    #!/bin/sh
    mkdir -p /logs/verifier
    if [ "$(cat /app/greeting.txt 2>/dev/null)" = "hello from a sandbox" ]; then echo 1; else echo 0; fi > /logs/verifier/reward.txt
`, ns, tenant))
	})

	AfterAll(func() {
		if CurrentSpecReport().Failed() {
			job, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "job/replay", "--tail=80"))
			_, _ = fmt.Fprintf(GinkgoWriter, "runner:\n%s\n", job)
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found"))
	})

	It("replays a ClaudeCode agent on a budgeted run key: the CLI does the task in its sandbox, and nothing is left behind", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: batch/v1
kind: Job
metadata: {name: replay, namespace: %[1]s}
spec:
  backoffLimit: 0
  template:
    spec:
      serviceAccountName: harbor
      restartPolicy: Never
      containers:
      - name: harbor
        image: %[2]s
        args: ["-p", "/tasks/replay-greeting", "-n", "1"]
        env:
        - {name: AGENTIDP_SANDBOX_URL, value: "http://evals-sandbox-server.%[1]s.svc.cluster.local"}
        - {name: AGENTIDP_SANDBOX_TOKEN_FILE, value: /var/run/agentidp/token}
        - {name: AGENTIDP_REPLAY_AGENT, value: coder}
        - {name: AGENTIDP_REPLAY_BUDGET_USD, value: "1"}
        volumeMounts:
        - {name: token, mountPath: /var/run/agentidp}
        - {name: task, mountPath: /tasks/replay-greeting}
      volumes:
      - {name: token, projected: {sources: [{serviceAccountToken: {audience: agentidp-sandbox, expirationSeconds: 3600, path: token}}]}}
      - name: task
        configMap:
          name: replay-greeting
          items:
          - {key: task.toml, path: task.toml}
          - {key: instruction.md, path: instruction.md}
          - {key: test.sh, path: tests/test.sh, mode: 0755}
`, ns, e2eImage("harbor-runner")))
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "job/replay", "--for=condition=Complete", "--timeout=900s"))
		Expect(err).NotTo(HaveOccurred())
		msg, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "job-name=replay", "-o",
			"jsonpath={.items[0].status.containerStatuses[0].state.terminated.message}"))
		Expect(err).NotTo(HaveOccurred())
		var summary struct {
			Trials, Errors int
			MeanReward     *float64
			Replay         struct{ Agent, RunIdentity string }
		}
		Expect(json.Unmarshal([]byte(msg), &summary)).To(Succeed(), msg)
		Expect(summary.Trials).To(Equal(1), msg)
		Expect(summary.Errors).To(BeZero(), msg)
		Expect(summary.MeanReward).NotTo(BeNil(), msg)
		Expect(*summary.MeanReward).To(Equal(1.0), "the replayed CLI ran the model's shell call in its sandbox: "+msg)
		Expect(summary.Replay.Agent).To(Equal("coder"), msg)

		logs, err := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "job/replay"))
		Expect(err).NotTo(HaveOccurred())
		Expect(logs).To(ContainSubstring("-a claude-code"), "the ClaudeCode class replays as Harbor's claude-code agent")

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagents,secrets", "-o", "name"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(ContainSubstring(summary.Replay.RunIdentity), "the run identity and its key Secret are deleted")
			out, err = utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxes.agents.x-k8s.io", "-o", "name",
				"-l", "platform.agentidp.io/native-sandbox=evals"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "Harbor's stop deletes the trial's sandbox")
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
		Expect(strings.TrimSpace(summary.Replay.RunIdentity)).To(HavePrefix("coder-replay-"))
	})
})
