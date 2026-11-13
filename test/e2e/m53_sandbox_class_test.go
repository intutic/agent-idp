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

// M53: SandboxClass. A cluster-scoped class names where an agent's harness runs: agent-sandbox
// under a RuntimeClass, or an Agent Substrate actor in a WorkerPool of its own sandbox class. It
// proves, on kind:
//
//   - the chart's two classes are Ready where their backends are installed;
//   - a Declarative agent naming a Substrate class gets its own pool in its namespace (beside the
//     default one), answers a turn through the gateway from there, and the pool goes with its
//     last agent;
//   - an agent-sandbox class runs a sandboxed harness under the class's RuntimeClass;
//   - a class whose backend is missing is not Ready, and an agent naming it is admitted and waits,
//     saying why;
//   - a microvm class, only where a node offers /dev/kvm (kind on this hardware has none).
var _ = Describe("M53: sandbox classes (SandboxClass → agent-sandbox RuntimeClass or a Substrate pool per class)", Ordered, func() {
	hasGVisor := false
	const (
		testNamespace   = "e2e-m53"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		subClass        = "e2e-m53-sub"
		subPool         = "kagent-default-" + subClass
		asClass         = "e2e-m53-runsc"
		runtimeClass    = "e2e-m53-runsc"
		missingClass    = "e2e-m53-missing"
	)
	condition := func(kind, name, condType string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kind, name, "-o",
			fmt.Sprintf(`jsonpath={.status.conditions[?(@.type=="%[1]s")].status}|{.status.conditions[?(@.type=="%[1]s")].reason}|{.status.conditions[?(@.type=="%[1]s")].message}`, condType)))
		return out
	}
	classReady := func(name string) string {
		out, _ := utils.Run(exec.Command("kubectl", "get", "sandboxclass", name, "-o",
			`jsonpath={.status.conditions[?(@.type=="Ready")].status}|{.status.conditions[?(@.type=="Ready")].reason}`))
		return out
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "get", "crd", "sandboxclasses.platform.agentidp.io")); err != nil {
			Skip("the SandboxClass CRD is not installed: " + err.Error())
		}
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")
		// A second RuntimeClass like the cluster's gvisor one: handler runsc on kind, GKE Sandbox's
		// handler and node scheduling on a GKE lane with a GKE Sandbox pool.
		if gvisor, err := utils.Run(exec.Command("kubectl", "get", "runtimeclass", "gvisor", "-o", "json")); err == nil {
			var rc map[string]any
			Expect(json.Unmarshal([]byte(gvisor), &rc)).To(Succeed())
			rcJSON, _ := json.Marshal(map[string]any{"apiVersion": "node.k8s.io/v1", "kind": "RuntimeClass",
				"metadata": map[string]any{"name": runtimeClass}, "handler": rc["handler"], "scheduling": rc["scheduling"], "overhead": rc["overhead"]})
			applyManifestM15(string(rcJSON))
			hasGVisor = true
		}
		applyManifestM15(fmt.Sprintf(`
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: %[3]s}
spec: {provider: substrate, substrate: {sandboxClass: gvisor}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: %[4]s}
spec: {provider: agent-sandbox, agentSandbox: {runtimeClassName: %[2]s}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: %[5]s}
spec: {provider: agent-sandbox, agentSandbox: {runtimeClassName: e2e-m53-no-such-runtime}}
---
apiVersion: v1
kind: Secret
metadata: {name: m53-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: v1
kind: Pod
metadata: {name: %[6]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"]}
`, testNamespace, runtimeClass, subClass, asClass, missingClass, curlPodNameM15))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", "--all", "--ignore-not-found", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "workspace", "--all", "--ignore-not-found", "--wait=true", "--timeout=120s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "sandboxclass", subClass, asClass, missingClass, "e2e-m53-vm", "--ignore-not-found"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "runtimeclass", runtimeClass, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "get", "sandboxclasses", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "sandboxclasses:\n%s\n", out)
			out, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "workspaces,managedagents,workerpools.ate.dev,networkpolicies,pods", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\n", out)
		}
	})

	It("reports the chart's classes and the spec's own Ready where their backends exist", func() {
		Eventually(func(g Gomega) {
			for _, name := range []string{"gvisor", "substrate-gvisor", subClass, asClass} {
				g.Expect(classReady(name)).To(HavePrefix("True|BackendInstalled"), name)
			}
			g.Expect(classReady(missingClass)).To(Equal("False|RuntimeClassMissing"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("runs a Declarative agent on a Substrate class in a pool of its own, answering through the gateway", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: on-substrate, namespace: %s}
spec:
  harness: {type: Declarative, systemMessage: "You run on a sandbox class."}
  model: {backend: ExternalAPI, provider: openai, model: mockllm}
  sandbox: {className: %s}
`, testNamespace, subClass))

		By("the Workspace creates the class's pool beside the default one")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "workerpool.ate.dev", subPool, "-o",
				`jsonpath={.spec.sandboxClasses[0].name}|{.status.readyReplicas}|{.metadata.labels.platform\.agentidp\.io/sandbox-class}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("gvisor|1|" + subClass))
			g.Expect(condition("workspace", "default", "SandboxClassPoolsReady")).To(HavePrefix("True|ClassPoolsReady"))
			g.Expect(condition("workspace", "default", "Ready")).To(HavePrefix("True|"))
		}, 5*time.Minute, 5*time.Second).Should(Succeed())

		By("the agent's Harness names that pool and kagent runs it there")
		Eventually(func(g Gomega) {
			g.Expect(condition("managedagent", "on-substrate", "HarnessReady")).To(HavePrefix("True|AgentReady"))
			g.Expect(condition("managedagent", "on-substrate", "NetworkReady")).To(ContainSubstring(subPool))
		}, 8*time.Minute, 10*time.Second).Should(Succeed())
		ref, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "harnesses.api.kagent.dev", "on-substrate-harness", "-o",
			"jsonpath={.spec.substrate.workerPoolRef.name}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(ref).To(Equal(subPool))

		By("a turn through the gateway is answered")
		Eventually(func(g Gomega) {
			status, reply := gatewayRPC(gatewayEndpoint, testNamespace, "on-substrate", fmt.Sprintf(
				`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"kind":"message","role":"user","messageId":"m-%d","contextId":"m53","parts":[{"kind":"text","text":"hello class"}]}}}`,
				time.Now().UnixNano()), false)
			g.Expect(status).To(Equal(200), reply)
			g.Expect(reply).To(ContainSubstring("hello class"), "mockllm echoes the prompt")
		}, 5*time.Minute, 10*time.Second).Should(Succeed())

		By("deleting the class's last agent removes its pool and policy")
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", "on-substrate", "--wait=true", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "workerpool.ate.dev,networkpolicy", "--no-headers", "-o", "name"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(ContainSubstring(subPool))
			g.Expect(out).To(ContainSubstring("workerpool.ate.dev/kagent-default"), "the namespace's own pool stays")
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("runs a sandboxed harness under an agent-sandbox class's RuntimeClass", func() {
		if !hasGVisor {
			Skip("no RuntimeClass gvisor on this cluster: the agent-sandbox class needs gVisor nodes")
		}
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: on-runsc, namespace: %s}
spec:
  harness: {type: Custom, image: %q}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m53-key}
  sandbox: {className: %s, ttlSeconds: 600}
`, testNamespace, e2eImage("harness-echo"), asClass))
		Eventually(func(g Gomega) {
			g.Expect(condition("managedagent", "on-runsc", "SandboxReady")).To(HavePrefix("True|"))
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pods", "-o",
				`jsonpath={range .items[*]}{.metadata.name}={.spec.runtimeClassName}{"\n"}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(MatchRegexp(`on-runsc.*=`+runtimeClass+`\n`), "the sandbox pod runs under the class's RuntimeClass, as written")
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		enabled, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", "on-runsc", "-o", "jsonpath={.spec.sandbox.enabled}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(enabled).To(Equal("true"), "admission set sandbox.enabled from the class's provider")
	})

	It("admits an agent naming a class whose backend is missing, and it waits saying why", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: on-missing, namespace: %s}
spec:
  harness: {type: Custom, image: "ghcr.io/intutic/harness-echo:dev"}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m53-key}
  sandbox: {className: %s}
`, testNamespace, missingClass))
		out, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("is not Ready on this cluster"), "admission warns")
		Eventually(func(g Gomega) {
			c := condition("managedagent", "on-missing", "SandboxReady")
			g.Expect(c).To(HavePrefix("False|SandboxClassNotReady|"))
			g.Expect(c).To(ContainSubstring("e2e-m53-no-such-runtime"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())

		By("an agent naming no class at all is refused")
		cmd = exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: on-nothing, namespace: %s}
spec:
  harness: {type: Declarative}
  model: {backend: ExternalAPI, provider: openai, model: mockllm}
  sandbox: {className: e2e-m53-never-made}
`, testNamespace))
		out, err = utils.Run(cmd)
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring("does not exist on this cluster"))
	})

	It("runs a microvm class where a node offers /dev/kvm", func() {
		out, err := utils.Run(exec.Command("kubectl", "get", "nodes", "-o", `jsonpath={range .items[*]}{.status.allocatable.ate\.dev/kvm}{"\n"}{end}`))
		Expect(err).NotTo(HaveOccurred())
		if strings.TrimSpace(out) == "" {
			Skip("no node offers ate.dev/kvm: microvm needs /dev/kvm (kind on Apple silicon has none)")
		}
		applyManifestM15(`
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: e2e-m53-vm}
spec:
  provider: substrate
  substrate: {sandboxClass: microvm, workerImage: "ghcr.io/kagent-dev/substrate/ateworker-microvm:v1.0.0"}
`)
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "sandboxclass", "e2e-m53-vm", "--ignore-not-found"))
		})
		Eventually(func() string { return classReady("e2e-m53-vm") }, 2*time.Minute, 5*time.Second).Should(HavePrefix("True|"))

		By("a Declarative agent on the class runs in a microVM pool and answers through the gateway")
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: on-microvm, namespace: %s}
spec:
  harness: {type: Declarative, systemMessage: "You run in a microVM."}
  model: {backend: ExternalAPI, provider: openai, model: mockllm}
  sandbox: {className: e2e-m53-vm}
`, testNamespace))
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", "on-microvm", "--ignore-not-found", "--timeout=180s"))
		})
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "workerpool.ate.dev", "kagent-default-e2e-m53-vm", "-o",
				`jsonpath={.spec.sandboxClasses[0].name}|{.status.readyReplicas}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("microvm|1"))
			g.Expect(condition("managedagent", "on-microvm", "HarnessReady")).To(HavePrefix("True|AgentReady"))
		}, 10*time.Minute, 10*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			status, reply := gatewayRPC(gatewayEndpoint, testNamespace, "on-microvm", fmt.Sprintf(
				`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"kind":"message","role":"user","messageId":"m-%d","contextId":"m53vm","parts":[{"kind":"text","text":"hello microvm"}]}}}`,
				time.Now().UnixNano()), false)
			g.Expect(status).To(Equal(200), reply)
			g.Expect(reply).To(ContainSubstring("hello microvm"), "mockllm echoes the prompt")
		}, 8*time.Minute, 10*time.Second).Should(Succeed())
	})
})
