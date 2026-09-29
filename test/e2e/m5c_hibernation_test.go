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
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M5c: filesystem-preserving pause. An agent-scoped sandbox with hibernation=Suspend and a
// workspace volume is suspended at its idle deadline — ttlSeconds after the gateway last saw
// a request for it (pod gone, Service and PVC kept, phase Hibernated); the first request
// through the gateway is answered 503 + Retry-After and resumes it; the same PVC is mounted again and a file written to the workspace while the
// sandbox slept is there for the harness. The harness images are distroless, so the file
// is written and read through a helper pod that mounts the PVC while the sandbox has no
// pod of its own (the volume is ReadWriteOnce).
var _ = Describe("M5c: sandbox hibernation (hibernation=Suspend suspends at the idle deadline, keeps the workspace PVC, and the first gateway request resumes it)", Ordered, func() {
	const (
		testNamespace   = "e2e-m5c"
		agentName       = "napping-agent"
		apiKeySecret    = "sandbox-key"
		guardrailPolicy = "e2e-m5c-guardrails"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		// curlGatewayM15 drives this pod by name in whatever namespace it is given.
		curlPod = curlPodNameM15
	)
	sandboxName := agentName + "-sandbox"
	pvcName := "workspace-" + sandboxName

	kubectl := func(args ...string) (string, error) {
		return utils.Run(exec.Command("kubectl", append([]string{"-n", testNamespace}, args...)...))
	}
	sandboxMode := func() string {
		out, _ := kubectl("get", "sandboxes.agents.x-k8s.io", sandboxName, "-o", "jsonpath={.spec.operatingMode}")
		return strings.TrimSpace(out)
	}
	agentPhase := func() string {
		out, _ := kubectl("get", "managedagent", agentName, "-o", "jsonpath={.status.phase}")
		return strings.TrimSpace(out)
	}
	// agent-sandbox names the pod after the Sandbox.
	sandboxPods := func() string {
		out, _ := kubectl("get", "pod", sandboxName, "--no-headers", "--ignore-not-found")
		return strings.TrimSpace(out)
	}
	// workspaceFile runs script in a helper pod that mounts the workspace PVC; only valid
	// while the sandbox has no pod (ReadWriteOnce).
	workspaceFile := func(name, script string) string {
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
spec:
  restartPolicy: Never
  containers:
  - name: fs
    image: busybox:1.37
    command: ["sh", "-c", %q]
    volumeMounts:
    - {name: workspace, mountPath: /workspace}
  volumes:
  - name: workspace
    persistentVolumeClaim: {claimName: %s}
`, name, testNamespace, script, pvcName))
		DeferCleanup(func() { _, _ = kubectl("delete", "pod", name, "--ignore-not-found", "--wait=false") })
		_, err := kubectl("wait", "--for=jsonpath={.status.phase}=Succeeded", "pod/"+name, "--timeout=120s")
		Expect(err).NotTo(HaveOccurred())
		out, err := kubectl("logs", name)
		Expect(err).NotTo(HaveOccurred())
		_, _ = kubectl("delete", "pod", name, "--wait=true")
		return strings.TrimSpace(out)
	}

	BeforeAll(func() {
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		_, err = kubectl("create", "secret", "generic", apiKeySecret, "--from-literal=api-key=sk-dummy-mockllm-not-real")
		Expect(err).NotTo(HaveOccurred())
		// A GuardrailPolicy gives the agent its guardian sidecar, and with it the model path
		// (guardian → LiteLLM → mockllm). Found live: without one the harness dials mockllm
		// directly and mockllm's NetworkPolicy, which admits guardian-bearing pods only, drops
		// the call — the card answers, message/send never does.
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
`, guardrailPolicy, testNamespace))
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(fmt.Sprintf(`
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
`, curlPod, testNamespace))
			_, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
		}, 15*time.Second, time.Second).Should(Succeed())
		_, err = kubectl("wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=60s")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := kubectl("get", "managedagents,sandboxclaims,sandboxes.agents.x-k8s.io,pvc,pods", "-o", "wide")
			_, _ = fmt.Fprintf(GinkgoWriter, "M5c objects:\n%s\n", out)
			ma, _ := kubectl("get", "managedagent", agentName, "-o", "yaml")
			_, _ = fmt.Fprintf(GinkgoWriter, "ManagedAgent:\n%s\n", ma)
		}
	})

	It("keeps the workspace across a suspend/resume cycle driven by the idle deadline and a gateway request", func() {
		By("applying a sandboxed agent that suspends 90 s after its last activity, with a 1Gi workspace")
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
    systemMessage: "e2e-m5c napping agent"
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
  guardrails:
    policyRef: %s
  sandbox:
    enabled: true
    ttlSeconds: 90
    hibernation: Suspend
    workspace:
      size: 1Gi
`, agentName, testNamespace, apiKeySecret, guardrailPolicy))

		By("the sandbox pod comes up with the workspace PVC mounted, and the agent is reachable through the gateway")
		endpoint := waitForGatewayEndpointM15(testNamespace, agentName, gatewayEndpoint)
		Eventually(func(g Gomega) {
			out, err := kubectl("get", "pod", sandboxName, "-o", "jsonpath={.spec.volumes[?(@.persistentVolumeClaim)].persistentVolumeClaim.claimName}")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal(pvcName))
		}, 60*time.Second, 2*time.Second).Should(Succeed())
		out, err := kubectl("get", "pvc", pvcName, "-o", "jsonpath={.status.phase}")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("Bound"))
		expectGatewayAgentCardM15(testNamespace, endpoint, agentName)
		reply := curlGatewayM15(testNamespace, endpoint, `{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":"before the nap"}],"messageId":"m1"}}}`)
		Expect(reply).To(ContainSubstring(`"result"`), reply)

		By("90 s after that turn the operator suspends the Sandbox: pod gone, phase Hibernated, PVC and Service kept")
		Eventually(sandboxMode, 3*time.Minute, 5*time.Second).Should(Equal("Suspended"))
		Eventually(sandboxPods, 90*time.Second, 3*time.Second).Should(BeEmpty(), "the suspended sandbox keeps no pod")
		Eventually(agentPhase, 90*time.Second, 3*time.Second).Should(Equal("Hibernated"))
		out, err = kubectl("get", "managedagent", agentName, "-o", `jsonpath={.status.conditions[?(@.type=="Ready")].reason}`)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("SandboxSuspended"), "hibernation is the agent's idle policy, not a failure")
		out, err = kubectl("get", "pvc", pvcName, "-o", "jsonpath={.status.phase}")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("Bound"), "the workspace survives the suspension")
		_, err = kubectl("get", "svc", sandboxName)
		Expect(err).NotTo(HaveOccurred(), "the Service (and the gateway route) survive the suspension")

		By("writing boots.log onto the sleeping workspace")
		Expect(workspaceFile("m5c-writer", "echo boot-before-resume >> /workspace/boots.log && cat /workspace/boots.log")).To(Equal("boot-before-resume"))

		By("the first request through the gateway is answered 503 + Retry-After and resumes the sandbox")
		script := fmt.Sprintf(`curl -sS -m 10 -o /dev/null -w '%%{http_code} %%{header_json}' -X POST %s `+gatewayAuthShell()+` -H "Content-Type: application/json" -d '{"jsonrpc":"2.0","id":"2","method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":"wake up"}],"messageId":"m2"}}}'`, endpoint)
		first, err := kubectl("exec", curlPod, "--", "sh", "-c", script)
		Expect(err).NotTo(HaveOccurred())
		Expect(first).To(HavePrefix("503"), "the resume request itself cannot be served yet: %s", first)
		Expect(strings.ToLower(first)).To(ContainSubstring(`"retry-after"`), first)
		Eventually(sandboxMode, 60*time.Second, 2*time.Second).Should(Equal("Running"))
		Eventually(agentPhase, 3*time.Minute, 3*time.Second).Should(Equal("Ready"))

		By("the resumed pod mounts the same PVC and answers the retried message")
		out, err = kubectl("get", "pod", sandboxName, "-o", "jsonpath={.spec.volumes[?(@.persistentVolumeClaim)].persistentVolumeClaim.claimName}")
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(Equal(pvcName))
		pvcs, err := kubectl("get", "pvc", "--no-headers")
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Split(strings.TrimSpace(pvcs), "\n")).To(HaveLen(1), "no second volume was created: %s", pvcs)
		reply = curlGatewayM15(testNamespace, endpoint, `{"jsonrpc":"2.0","id":"3","method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":"after the nap"}],"messageId":"m3"}}}`)
		Expect(reply).To(ContainSubstring(`"result"`), reply)

		By("the next idle deadline suspends it again, and boots.log is still there")
		Eventually(sandboxMode, 3*time.Minute, 5*time.Second).Should(Equal("Suspended"))
		Eventually(sandboxPods, 90*time.Second, 3*time.Second).Should(BeEmpty())
		Expect(workspaceFile("m5c-reader", "cat /workspace/boots.log")).To(Equal("boot-before-resume"))
	})

	It("deletes the workspace with the agent", func() {
		_, err := kubectl("delete", "managedagent", agentName, "--wait=true", "--timeout=120s")
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() string {
			out, _ := kubectl("get", "pvc", "--no-headers", "--ignore-not-found")
			return strings.TrimSpace(out)
		}, 2*time.Minute, 3*time.Second).Should(BeEmpty(), "the PVC belongs to the Sandbox, which goes with the agent")
	})
})
