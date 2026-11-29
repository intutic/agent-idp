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
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M58 (provider-hub part 2, slice 13): Kata Containers as an agent-sandbox class.
//   - Everywhere: a class whose RuntimeClass selects no node stays Ready and says so (a pool that
//     scales from zero must still get its first pod).
//   - Where a Kata RuntimeClass has a node (the KVM lane, hack/lanes/kvm-up.sh): a sandboxed
//     harness on a Kata class runs under it, in its own kernel.
var _ = Describe("M58: Kata Containers as a sandbox class", Ordered, func() {
	const testNamespace = "e2e-m58"
	kataRC := cmp.Or(os.Getenv("E2E_KATA_RUNTIMECLASS"), "kata-qemu-runtime-rs")
	classReady := func(name string) string {
		out, _ := utils.Run(exec.Command("kubectl", "get", "sandboxclass", name, "-o",
			`jsonpath={.status.conditions[?(@.type=="Ready")].status}|{.status.conditions[?(@.type=="Ready")].reason}|{.status.conditions[?(@.type=="Ready")].message}`))
		return out
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "get", "crd", "sandboxclasses.platform.agentidp.io")); err != nil {
			Skip("the SandboxClass CRD is not installed: " + err.Error())
		}
		// A previous run's namespace may still be terminating (its AfterAll does not wait).
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=300s"))
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", "--all", "--ignore-not-found", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "sandboxclass", "e2e-m58-unscheduled", "e2e-m58-kata", "--ignore-not-found"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "runtimeclass", "e2e-m58-unscheduled", "--ignore-not-found"))
	})

	It("keeps a class whose RuntimeClass matches no node Ready, saying so", func() {
		applyManifestM15(`
---
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata: {name: e2e-m58-unscheduled}
handler: kata-qemu-runtime-rs
scheduling: {nodeSelector: {e2e.agentidp.io/no-such-node: "true"}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: e2e-m58-unscheduled}
spec: {provider: agent-sandbox, agentSandbox: {runtimeClassName: e2e-m58-unscheduled}}
`)
		Eventually(func(g Gomega) {
			g.Expect(classReady("e2e-m58-unscheduled")).To(And(HavePrefix("True|BackendInstalled|"), ContainSubstring("no node matches its nodeSelector")))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("runs a sandboxed harness on a Kata class, in a kernel of its own", func() {
		selector, err := utils.Run(exec.Command("kubectl", "get", "runtimeclass", kataRC, "-o", "jsonpath={.scheduling.nodeSelector}"))
		if err != nil {
			Skip(fmt.Sprintf("no RuntimeClass %s here: Kata runs on the KVM lane (hack/lanes/kvm-up.sh)", kataRC))
		}
		nodes, _ := utils.Run(exec.Command("kubectl", "get", "nodes", "-l", "katacontainers.io/kata-runtime=true", "-o", "name"))
		if strings.TrimSpace(nodes) == "" {
			Skip(fmt.Sprintf("RuntimeClass %s (nodeSelector %s) has no Kata node here", kataRC, selector))
		}
		_, _ = utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		applyManifestM15(fmt.Sprintf(`
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: e2e-m58-kata}
spec: {provider: agent-sandbox, isolation: Sandboxed, agentSandbox: {runtimeClassName: %[2]s}}
---
apiVersion: v1
kind: Secret
metadata: {name: m58-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: on-kata, namespace: %[1]s}
spec:
  harness: {type: Custom, image: %[3]q}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m58-key}
  sandbox: {className: e2e-m58-kata, ttlSeconds: 600}
`, testNamespace, kataRC, e2eImage("harness-echo")))
		Eventually(func(g Gomega) {
			g.Expect(classReady("e2e-m58-kata")).To(HavePrefix("True|BackendInstalled|"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())

		var pod string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pods", "-o",
				`jsonpath={range .items[?(@.spec.runtimeClassName=="`+kataRC+`")]}{.metadata.name}|{.status.phase}{"\n"}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("on-kata"))
			g.Expect(out).To(ContainSubstring("|Running"))
			pod = strings.Split(strings.TrimSpace(out), "|")[0]
		}, 8*time.Minute, 10*time.Second).Should(Succeed())

		By("a pod under the same RuntimeClass runs in a kernel of its own, not its node's")
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata: {name: kernel-probe, namespace: %s}
spec:
  runtimeClassName: %s
  restartPolicy: Never
  containers:
  - {name: probe, image: "busybox:1.37", command: ["sh", "-c", "uname -r; sleep 600"]}
`, testNamespace, kataRC))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/kernel-probe", "--timeout=300s"))
		Expect(err).NotTo(HaveOccurred())
		node, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pod", "kernel-probe", "-o", "jsonpath={.spec.nodeName}"))
		Expect(err).NotTo(HaveOccurred())
		hostKernel, err := utils.Run(exec.Command("kubectl", "get", "node", node, "-o", "jsonpath={.status.nodeInfo.kernelVersion}"))
		Expect(err).NotTo(HaveOccurred())
		var guestKernel string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "logs", "kernel-probe"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).NotTo(BeEmpty(), "Kata streams a container's output a moment after it starts")
			guestKernel = out
		}, time.Minute, 3*time.Second).Should(Succeed())
		_, _ = fmt.Fprintf(GinkgoWriter, "M58 node %s kernel %s; Kata pod kernel %s; agent pod %s\n", node, hostKernel, strings.TrimSpace(guestKernel), pod)
		Expect(strings.TrimSpace(guestKernel)).NotTo(BeEmpty())
		Expect(strings.TrimSpace(guestKernel)).NotTo(Equal(strings.TrimSpace(hostKernel)))
	})
})
