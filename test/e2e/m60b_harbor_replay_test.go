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
var _ = Describe("M60b: Harbor evaluates a ManagedAgent by Replay", Ordered, ContinueOnFailure, func() {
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
  maxSandboxes: 2
  idleTTLSeconds: 1800
  tenantRef: %[2]s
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
    mockllm-write-file: /app/greeting.txt: hello from a sandbox
  test.sh: |
    #!/bin/sh
    mkdir -p /logs/verifier
    if [ "$(cat /app/greeting.txt 2>/dev/null)" = "hello from a sandbox" ]; then echo 1; else echo 0; fi > /logs/verifier/reward.txt
`, ns, tenant))
		// The runner calls the sandbox server at once: a server not yet serving fails the trial with ConnectError.
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "sandboxservice/evals", "--for=condition=Ready", "--timeout=300s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		if CurrentSpecReport().Failed() {
			job, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "-l", "platform.agentidp.io/eval-runner=true", "--tail=80"))
			_, _ = fmt.Fprintf(GinkgoWriter, "runners:\n%s\n", job)
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found"))
	})

	// replay runs a Harbor Replay of a new agent of harness type typ and checks it scored 1 and
	// left nothing behind.
	replay := func(typ, harborAgent string) {
		agent := strings.ToLower(typ)
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %[3]s, namespace: %[1]s}
spec:
  tenantRef: %[4]s
  harness:
    type: %[5]s
    systemMessage: You are the team's coding agent.
  model: {backend: ExternalAPI, provider: openai, model: mockllm}
---
apiVersion: batch/v1
kind: Job
metadata: {name: replay-%[3]s, namespace: %[1]s}
spec:
  backoffLimit: 0
  template:
    metadata: {labels: {platform.agentidp.io/eval-runner: "true"}}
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
        - {name: AGENTIDP_REPLAY_AGENT, value: %[3]s}
        - {name: AGENTIDP_REPLAY_BUDGET_USD, value: "1000"}  # mockllm bills $0.01 a token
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
`, ns, e2eImage("harbor-runner"), agent, tenant, typ))
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "job/replay-"+agent, "--for=condition=Complete", "--timeout=1200s"))
		Expect(err).NotTo(HaveOccurred())
		msg, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "job-name=replay-"+agent, "-o",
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
		Expect(summary.Replay.Agent).To(Equal(agent), msg)

		logs, err := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "job/replay-"+agent))
		Expect(err).NotTo(HaveOccurred())
		Expect(logs).To(ContainSubstring("-a "+harborAgent), "the %s class replays as Harbor's %s agent", typ, harborAgent)

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagents,secrets", "-o", "name"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(ContainSubstring(summary.Replay.RunIdentity), "the run identity and its key Secret are deleted")
			out, err = utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxes.agents.x-k8s.io", "-o", "name",
				"-l", "platform.agentidp.io/native-sandbox=evals"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "Harbor's stop deletes the trial's sandbox")
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
		Expect(strings.TrimSpace(summary.Replay.RunIdentity)).To(HavePrefix(agent + "-replay-"))
	}

	It("replays a ClaudeCode agent on a budgeted run key: the CLI does the task in its sandbox, and nothing is left behind", func() {
		replay("ClaudeCode", "claude-code")
	})
	// Each installs its CLI from the internet in the sandbox (a few minutes each): nightly.
	for _, tc := range []struct{ typ, agent string }{
		{"Codex", "codex"}, {"Aider", "aider"}, {"Goose", "goose"}, {"OpenCode", "opencode"},
		{"OpenHands", "openhands-sdk"}, {"QwenCode", "qwen-coder"}, {"Pi", "pi"},
	} {
		It(fmt.Sprintf("[nightly] replays a %s agent as Harbor's %s", tc.typ, tc.agent), func() {
			replay(tc.typ, tc.agent)
		})
	}
})

// M60b by Bridge: the agent as it runs on the platform. For each trial the runner clones an AutoGen
// agent with one more tool, an MCP server in the runner whose `shell` tool runs in the trial's
// sandbox, and asks the clone over A2A through the gateway. mockllm has the clone call that tool
// with the task's command, so a reward of 1 means gateway → harness → guardian → model → tool →
// sandbox, end to end; the clone, its ToolBinding and Secret are gone afterwards.
var _ = Describe("M60b: Harbor evaluates a ManagedAgent by Bridge", Ordered, func() {
	const (
		ns     = "e2e-m60bb"
		tenant = "e2e-m60bb"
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
kind: Secret
metadata: {name: model-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: default-guardrails, namespace: %[1]s}
spec: {dlp: {pii: false, secrets: true, action: redact}}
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
rules: [{apiGroups: [""], resources: [secrets], verbs: [get, create, delete]}]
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
  native: {user: Root, images: ["docker.io/library/python:"]}
  callers: [%[1]s]
  auth: {serviceAccounts: [{namespace: %[1]s, name: harbor}]}
  maxSandboxes: 2
  idleTTLSeconds: 1800
  tenantRef: %[2]s
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: helper, namespace: %[1]s}
spec:
  tenantRef: %[2]s
  harness: {type: AutoGen, systemMessage: "You work in the task's sandbox through your sandbox tool."}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: model-key}
  sandbox: {enabled: true}
---
apiVersion: v1
kind: Service
metadata: {name: harbor-bridge, namespace: %[1]s}
spec:
  selector: {job-name: bridge}
  ports: [{port: 8765, targetPort: 8765}]
---
apiVersion: v1
kind: ConfigMap
metadata: {name: greeting, namespace: %[1]s}
data:
  task.toml: |
    version = "1.0"
    [verifier]
    timeout_sec = 120.0
    [agent]
    timeout_sec = 900.0
    [environment]
    docker_image = "python:3.12-slim-bookworm"
  instruction.md: |
    Write the line hello from a sandbox to /app/greeting.txt.
    mockllm-call-shell: mkdir -p /app && echo 'hello from a sandbox' > /app/greeting.txt
    mockllm-write-file: /app/greeting.txt: hello from a sandbox
  test.sh: |
    #!/bin/sh
    mkdir -p /logs/verifier
    if [ "$(cat /app/greeting.txt 2>/dev/null)" = "hello from a sandbox" ]; then echo 1; else echo 0; fi > /logs/verifier/reward.txt
`, ns, tenant))
		// The runner calls the sandbox server at once: a server not yet serving fails the trial with ConnectError.
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "sandboxservice/evals", "--for=condition=Ready", "--timeout=300s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagents,toolbindings,pods", "-o", "wide"))
			job, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "job/bridge", "--tail=80"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nrunner:\n%s\n", out, job)
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found"))
	})

	It("clones the agent per trial with the sandbox as its MCP tool, asks it through the gateway, and cleans up", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: batch/v1
kind: Job
metadata: {name: bridge, namespace: %[1]s}
spec:
  backoffLimit: 0
  template:
    metadata: {labels: {platform.agentidp.io/eval-runner: "true"}}
    spec:
      serviceAccountName: harbor
      restartPolicy: Never
      containers:
      - name: harbor
        image: %[2]s
        args: ["-p", "/tasks/greeting", "-n", "1"]
        ports: [{containerPort: 8765}]
        env:
        - {name: AGENTIDP_SANDBOX_URL, value: "http://evals-sandbox-server.%[1]s.svc.cluster.local"}
        - {name: AGENTIDP_SANDBOX_TOKEN_FILE, value: /var/run/agentidp/token}
        - {name: AGENTIDP_BRIDGE_AGENT, value: helper}
        - {name: AGENTIDP_BRIDGE_SERVICE, value: harbor-bridge.%[1]s.svc.cluster.local}
        - {name: AGENTIDP_GATEWAY_TOKEN_FILE, value: /var/run/agentidp-gateway/token}
        volumeMounts:
        - {name: token, mountPath: /var/run/agentidp}
        - {name: gateway, mountPath: /var/run/agentidp-gateway}
        - {name: task, mountPath: /tasks/greeting}
      volumes:
      - {name: token, projected: {sources: [{serviceAccountToken: {audience: agentidp-sandbox, expirationSeconds: 3600, path: token}}]}}
      - {name: gateway, projected: {sources: [{serviceAccountToken: {audience: agentidp-gateway, expirationSeconds: 3600, path: token}}]}}
      - name: task
        configMap:
          name: greeting
          items:
          - {key: task.toml, path: task.toml}
          - {key: instruction.md, path: instruction.md}
          - {key: test.sh, path: tests/test.sh, mode: 0755}
`, ns, e2eImage("harbor-runner")))
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "job/bridge", "--for=condition=Complete", "--timeout=1500s"))
		Expect(err).NotTo(HaveOccurred())
		msg, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "job-name=bridge", "-o",
			"jsonpath={.items[0].status.containerStatuses[0].state.terminated.message}"))
		Expect(err).NotTo(HaveOccurred())
		var summary struct {
			Trials, Errors int
			MeanReward     *float64
			Bridge         struct{ Agent string }
		}
		Expect(json.Unmarshal([]byte(msg), &summary)).To(Succeed(), msg)
		Expect(summary.Trials).To(Equal(1), msg)
		Expect(summary.Errors).To(BeZero(), msg)
		Expect(summary.MeanReward).NotTo(BeNil(), msg)
		Expect(*summary.MeanReward).To(Equal(1.0), "the clone's harness called the sandbox tool with the task's command: "+msg)
		Expect(summary.Bridge.Agent).To(Equal("helper"), msg)

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagents,toolbindings,secrets", "-o", "name",
				"-l", "platform.agentidp.io/bridge-of"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "the clone, its ToolBinding and Secret are deleted")
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})
})
