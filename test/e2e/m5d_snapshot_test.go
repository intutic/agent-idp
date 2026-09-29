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

// M5d: memory-preserving pause. An agent-scoped sandbox with hibernation=Snapshot is
// checkpointed at its idle deadline (GKE Pod Snapshots: the pod's memory and root filesystem
// to Cloud Storage), then suspended; the first request through the gateway resumes it, and the
// new pod is restored from the checkpoint — the same process, mid-conversation. harness-echo
// reports its boot ID and how many messages it has handled in every reply's metadata, which is
// the proof: a restored process keeps both, a cold start begins a new ID at one. The workspace
// volume is kept either way (snapshots never include volumes).
//
// GKE only: the lane is hack/serving/bootstrap-serving-gke.sh WITH_POD_SNAPSHOTS=1 (a GKE
// Sandbox node pool on N2, a snapshot bucket, the chart's sandboxSnapshots values). The spec
// skips where the cluster serves no podsnapshot.gke.io API. Tagged [nightly].
var _ = Describe("M5d: memory-preserving pause [nightly] (hibernation=Snapshot checkpoints at the idle deadline, suspends, and the resumed pod is the same process; a template change cold-starts and says so)", Ordered, func() {
	const (
		testNamespace   = "e2e-m5d"
		agentName       = "dreaming-agent"
		apiKeySecret    = "sandbox-key"
		guardrailPolicy = "e2e-m5d-guardrails"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		curlPod         = curlPodNameM15
	)
	sandboxName := agentName + "-sandbox"

	kubectl := func(args ...string) (string, error) {
		return utils.Run(exec.Command("kubectl", append([]string{"-n", testNamespace}, args...)...))
	}
	sandboxMode := func() string {
		out, _ := kubectl("get", "sandboxes.agents.x-k8s.io", sandboxName, "-o", "jsonpath={.spec.operatingMode}")
		return strings.TrimSpace(out)
	}
	memory := func() string {
		out, _ := kubectl("get", "managedagent", agentName, "-o", `jsonpath={.status.conditions[?(@.type=="SandboxMemory")].reason}`)
		return strings.TrimSpace(out)
	}
	var endpoint string
	// turn sends one message through the gateway and returns the harness's boot ID and count.
	turn := func(text string) (string, string) {
		reply := curlGatewayM15(testNamespace, endpoint, fmt.Sprintf(
			`{"jsonrpc":"2.0","id":"%[1]s","method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":"%[1]s"}],"messageId":"%[1]s-%[2]d"}}}`,
			text, time.Now().UnixNano()))
		var parsed struct {
			Result struct {
				Metadata map[string]string `json:"metadata"`
			} `json:"result"`
		}
		Expect(json.Unmarshal([]byte(reply), &parsed)).To(Succeed(), reply)
		Expect(parsed.Result.Metadata).To(HaveKey("bootID"), reply)
		return parsed.Result.Metadata["bootID"], parsed.Result.Metadata["handled"]
	}
	// wake sends the resuming request (answered 503 while the sandbox comes back) and waits for
	// the agent to be Ready.
	wake := func() {
		script := fmt.Sprintf(`curl -sS -m 10 -o /dev/null -w '%%{http_code}' -X POST %s `+gatewayAuthShell()+` -H "Content-Type: application/json" -d '{"jsonrpc":"2.0","id":"w","method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":"wake"}],"messageId":"w-%d"}}}'`,
			endpoint, time.Now().UnixNano())
		first, err := kubectl("exec", curlPod, "--", "sh", "-c", script)
		Expect(err).NotTo(HaveOccurred())
		Expect(first).To(Equal("503"), "the resume request itself is held back")
		Eventually(sandboxMode, 60*time.Second, 2*time.Second).Should(Equal("Running"))
		Eventually(func() string {
			out, _ := kubectl("get", "managedagent", agentName, "-o", "jsonpath={.status.phase}")
			return strings.TrimSpace(out)
		}, 5*time.Minute, 3*time.Second).Should(Equal("Ready"))
	}
	sleep := func() {
		Eventually(memory, 5*time.Minute, 5*time.Second).Should(Equal("Snapshotted"), "checkpointed before suspending")
		Eventually(sandboxMode, 2*time.Minute, 5*time.Second).Should(Equal("Suspended"))
		Eventually(func() string {
			out, _ := kubectl("get", "pod", sandboxName, "--no-headers", "--ignore-not-found")
			return strings.TrimSpace(out)
		}, 2*time.Minute, 3*time.Second).Should(BeEmpty())
	}

	BeforeAll(func() {
		out, err := utils.Run(exec.Command("kubectl", "api-resources", "--api-group=podsnapshot.gke.io", "-o", "name"))
		if err != nil || !strings.Contains(out, "podsnapshotmanualtriggers") {
			Skip("no GKE Pod Snapshots on this cluster (run hack/serving/bootstrap-serving-gke.sh WITH_POD_SNAPSHOTS=1)")
		}
		_, err = utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		_, err = kubectl("create", "secret", "generic", apiKeySecret, "--from-literal=api-key=sk-dummy-mockllm-not-real")
		Expect(err).NotTo(HaveOccurred())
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
---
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
`, guardrailPolicy, testNamespace, curlPod, testNamespace))
		_, err = kubectl("wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=90s")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=true", "--timeout=300s"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := kubectl("get", "managedagents,sandboxes.agents.x-k8s.io,pods,podsnapshotmanualtriggers,podsnapshots,podsnapshotpolicies", "-o", "wide")
			_, _ = fmt.Fprintf(GinkgoWriter, "M5d objects:\n%s\n", out)
			out, _ = kubectl("get", "podsnapshotmanualtriggers,podsnapshots", "-o", "yaml")
			_, _ = fmt.Fprintf(GinkgoWriter, "%s\n", out)
			out, _ = kubectl("get", "managedagent", agentName, "-o", "jsonpath={.status.conditions}")
			_, _ = fmt.Fprintf(GinkgoWriter, "conditions: %s\n", out)
		}
	})

	It("wakes into the same process after a checkpointed pause", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: Custom
    image: %s
    systemMessage: "e2e-m5d dreaming agent"
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  guardrails:
    policyRef: %s
  sandbox:
    enabled: true
    runtime: gvisor
    ttlSeconds: 90
    hibernation: Snapshot
    workspace:
      size: 1Gi
`, agentName, testNamespace, e2eImage("harness-echo"), apiKeySecret, guardrailPolicy))
		endpoint = waitForGatewayEndpointM15(testNamespace, agentName, gatewayEndpoint)
		expectGatewayAgentCardM15(testNamespace, endpoint, agentName)

		By("two turns: one process, two messages handled")
		boot, _ := turn("one")
		again, handled := turn("two")
		Expect(again).To(Equal(boot))
		Expect(handled).To(Equal("2"))

		By("idle for 90 s: checkpointed, then suspended with no pod")
		sleep()

		By("a request wakes it; the new pod is the old process")
		wake()
		Eventually(memory, 2*time.Minute, 3*time.Second).Should(Equal("Restored"))
		after, handled := turn("three")
		Expect(after).To(Equal(boot), "the restored process kept its boot ID")
		Expect(handled).To(Equal("3"), "and its count: the two turns before the pause, then this one")
	})

	It("cold-starts, and says so, when the template changed while it slept", func() {
		boot, _ := turn("before")
		sleep()
		By("changing the harness system message while suspended recreates the sandbox from a new template, and drops the snapshot: a restored process would keep its old environment")
		_, err := kubectl("patch", "managedagent", agentName, "--type=merge", "-p", `{"spec":{"harness":{"systemMessage":"e2e-m5d, rewritten"}}}`)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() string {
			out, _ := kubectl("get", "managedagent", agentName, "-o", "jsonpath={.status.phase}")
			return strings.TrimSpace(out)
		}, 5*time.Minute, 3*time.Second).Should(Equal("Ready"))
		after, handled := turn("after")
		Expect(after).NotTo(Equal(boot), "a new process")
		Expect(handled).To(Equal("1"))
		Eventually(memory, 2*time.Minute, 3*time.Second).Should(Equal("ColdStarted"), "GKE matched no snapshot to the new pod, and the condition says so")
	})
})
