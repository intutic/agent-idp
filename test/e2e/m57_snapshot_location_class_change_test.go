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

// M57 (provider-hub part 2, slice 12): two gaps a Substrate SandboxClass had.
//   - A class may name its own snapshot location: its actors' snapshots land under it, apart from
//     another class's.
//   - An agent may move to another class of the same provider. kagent starts new conversations in
//     the new pool and keeps running ones on the old pool's template, so the Workspace keeps the
//     old pool until the last session created against it ends.
var _ = Describe("M57: snapshot location per class, and an agent changing class", Ordered, func() {
	const (
		testNamespace   = "e2e-m57"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
		classA          = "e2e-m57-a"
		classB          = "e2e-m57-b"
		poolA           = "kagent-default-" + classA
		poolB           = "kagent-default-" + classB
		snapshotBucket  = "/data/ate-snapshots"
	)
	condition := func(kind, name, condType string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kind, name, "-o",
			fmt.Sprintf(`jsonpath={.status.conditions[?(@.type=="%[1]s")].status}|{.status.conditions[?(@.type=="%[1]s")].reason}|{.status.conditions[?(@.type=="%[1]s")].message}`, condType)))
		return out
	}
	turn := func(contextID, text string) (int, string) {
		return gatewayRPC(gatewayEndpoint, testNamespace, "mover", fmt.Sprintf(
			`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"kind":"message","role":"user","messageId":"m-%d","contextId":"%s","parts":[{"kind":"text","text":"%s"}]}}}`,
			time.Now().UnixNano(), contextID, text), false)
	}
	// snapshotPrefixes lists the top-level prefixes in Substrate's in-cluster object store (rustfs
	// keeps a bucket's objects as paths under its data directory).
	snapshotPrefixes := func() string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", "ate-system", "exec", "deploy/rustfs", "--", "ls", snapshotBucket))
		return out
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "get", "crd", "workerpools.ate.dev")); err != nil {
			Skip("Agent Substrate is not installed: " + err.Error())
		}
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")
		applyManifestM15(fmt.Sprintf(`
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: %[2]s}
spec: {provider: substrate, substrate: {sandboxClass: gvisor, snapshotLocation: "s3://ate-snapshots/e2e-m57-a"}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: %[3]s}
spec: {provider: substrate, substrate: {sandboxClass: gvisor, snapshotLocation: "s3://ate-snapshots/e2e-m57-b"}}
---
apiVersion: v1
kind: Pod
metadata: {name: %[4]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"]}
`, testNamespace, classA, classB, curlPodNameM15))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", "--all", "--ignore-not-found", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "agentsession", "--all", "--ignore-not-found", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "workspace", "--all", "--ignore-not-found", "--wait=true", "--timeout=120s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "sandboxclass", classA, classB, "e2e-m57-wrong", "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "workspaces,managedagents,agentsessions,workerpools.ate.dev", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nsnapshot prefixes: %s\n", out, snapshotPrefixes())
		}
	})

	It("refuses a snapshot location outside the install's storage back-end", func() {
		applyManifestM15(`
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: e2e-m57-wrong}
spec: {provider: substrate, substrate: {sandboxClass: gvisor, snapshotLocation: "gs://elsewhere/e2e-m57"}}
`)
		Eventually(func(g Gomega) {
			out, _ := utils.Run(exec.Command("kubectl", "get", "sandboxclass", "e2e-m57-wrong", "-o",
				`jsonpath={.status.conditions[?(@.type=="Ready")].status}|{.status.conditions[?(@.type=="Ready")].reason}`))
			g.Expect(out).To(Equal("False|SnapshotLocationSchemeMismatch"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("keeps a class's snapshots under its own location", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: mover, namespace: %s}
spec:
  harness: {type: Declarative, systemMessage: "You move between classes."}
  model: {backend: ExternalAPI, provider: openai, model: mockllm}
  sandbox: {className: %s}
`, testNamespace, classA))
		Eventually(func(g Gomega) {
			g.Expect(condition("managedagent", "mover", "HarnessReady")).To(HavePrefix("True|"))
		}, 10*time.Minute, 10*time.Second).Should(Succeed())
		ref, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "harnesses.api.kagent.dev", "mover-harness", "-o",
			"jsonpath={.spec.substrate.workerPoolRef.name}|{.spec.substrate.snapshotPolicy.location}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(ref).To(Equal(poolA + "|s3://ate-snapshots/e2e-m57-a"))

		status, reply := turn("e2e-m57-c1", "first on class A")
		Expect(status).To(Equal(200), reply)
		Expect(reply).To(ContainSubstring("first on class A"))
		Eventually(func(g Gomega) {
			prefixes := snapshotPrefixes()
			g.Expect(prefixes).To(ContainSubstring("e2e-m57-a"), "the class's golden snapshot is stored under its location")
			g.Expect(prefixes).NotTo(ContainSubstring("e2e-m57-b"))
		}, 3*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("moves the agent to another class: new conversations there, the running one finishing in the old pool", func() {
		By("the session of the running conversation records the pool it was created against")
		var oldSession string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions", "-o",
				`jsonpath={range .items[?(@.spec.contextId=="e2e-m57-c1")]}{.metadata.name}|{.status.workerPool}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(HaveSuffix("|" + poolA))
			oldSession = strings.Split(out, "|")[0]
		}, time.Minute, 5*time.Second).Should(Succeed())

		By("moving the agent to class B")
		_, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "patch", "managedagent", "mover", "--type=merge", "-p",
			`{"spec":{"sandbox":{"className":"`+classB+`"}}}`))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			ref, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "harnesses.api.kagent.dev", "mover-harness", "-o",
				"jsonpath={.spec.substrate.workerPoolRef.name}"))
			g.Expect(ref).To(Equal(poolB))
			g.Expect(condition("managedagent", "mover", "HarnessReady")).To(HavePrefix("True|"))
		}, 10*time.Minute, 10*time.Second).Should(Succeed())

		By("pool A is kept for the running conversation, and the Workspace says so")
		Eventually(func(g Gomega) {
			g.Expect(condition("workspace", "default", "SandboxClassPoolsReady")).To(And(HavePrefix("True|ClassPoolsDraining|"), ContainSubstring(poolA)))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())

		By("a new conversation answers from pool B")
		status, reply := turn("e2e-m57-c2", "new conversation on class B")
		Expect(status).To(Equal(200), reply)
		Expect(reply).To(ContainSubstring("new conversation on class B"))
		Eventually(func(g Gomega) {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "agentsessions", "-o",
				`jsonpath={range .items[?(@.spec.contextId=="e2e-m57-c2")]}{.status.workerPool}{end}`))
			g.Expect(out).To(Equal(poolB))
		}, time.Minute, 5*time.Second).Should(Succeed())

		By("the running conversation still answers")
		status, reply = turn("e2e-m57-c1", "second on the old conversation")
		Expect(status).To(Equal(200), reply)
		Expect(reply).To(ContainSubstring("second on the old conversation"))

		By("once that conversation ends, pool A goes")
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "agentsession", oldSession, "--wait=true", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "workerpool.ate.dev", "-o", "name"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(ContainSubstring(poolA))
			g.Expect(out).To(ContainSubstring(poolB))
			g.Expect(condition("workspace", "default", "SandboxClassPoolsReady")).To(HavePrefix("True|ClassPoolsReady|"))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})
})
