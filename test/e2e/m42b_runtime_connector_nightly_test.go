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
	"os/exec"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M42b: the failure paths of M42's runtime connector. A task the connector was running when it
// stopped is reported failed, saying so, and its turn is cancelled rather than left running
// unreported; the restarted connector registers the same runtime again (its daemon id is the
// RuntimeConnector's) and serves the next task. A task whose turn runs past the agent's
// spec.harness.turnTimeoutSeconds is reported failed with the harness's reason.
var _ = Describe("M42b: runtime connector failures [nightly] (a connector stopped mid-task, a turn past its timeout)", Ordered, func() {
	const (
		ns    = "e2e-m42b"
		probe = "e2e-m42b-curl"
	)
	mock := multicaMock{ns: ns, probe: probe}
	runtimeName := "Agent-IDP " + ns
	runtimeID := func() string {
		id, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "runtimeconnector", "board", "-o", "jsonpath={.status.runtimes[0].id}"))
		Expect(err).NotTo(HaveOccurred())
		return id
	}

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(ns, "")
		applyManifestM15(runtimeConnectorManifest(ns, probe, "    type: Custom\n    image: "+e2eImage("harness-chat")))
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+probe, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "runtimeconnector/board", "--for=condition=Registered", "--timeout=300s"))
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

	It("fails the task it was running when it stopped, cancels its turn, and serves on after its restart", func() {
		before := runtimeID()
		taskID, issueID := mock.queue(runtimeName, "Hold", "hold this turn mockllm-slow-300")
		mock.awaitTask(taskID, 3*time.Minute, func(g Gomega, t multicaTask) {
			g.Expect(t.Session).NotTo(BeEmpty(), "the turn has started")
		})
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "delete", "pod", "-l", "platform.agentidp.io/runtime-connector=board", "--wait=false"))
		Expect(err).NotTo(HaveOccurred())
		failed := mock.awaitTask(taskID, 2*time.Minute, func(g Gomega, t multicaTask) {
			g.Expect(t.Status).To(Equal("failed"))
		})
		Expect(failed.Error).To(ContainSubstring("connector stopped"))
		Expect(failed.FailReason).To(Equal("agent_error.process_failure"))

		By("the turn was cancelled, not left running: the harness's own task record says so")
		// harness-chat keeps its tasks in its workspace (contract 0.3, §3a); distroless, so python.
		read := `import glob, json
for f in glob.glob("/workspace/.arc/tasks/*.json"):
    d = json.load(open(f))
    print(d["state"], d["contextId"])`
		Eventually(func(g Gomega) {
			pods, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "agents.x-k8s.io/claim-uid", "-o", "name"))
			g.Expect(err).NotTo(HaveOccurred())
			var states string
			for _, pod := range utils.GetNonEmptyLines(pods) {
				out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "exec", pod, "--", "python3", "-c", read))
				states += out
			}
			g.Expect(states).To(ContainSubstring("canceled multica-" + issueID))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())

		By("the restarted connector registers the same runtime and serves the next task")
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "rollout", "status", "deploy/board-connector", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(runtimeID, 2*time.Minute, 5*time.Second).Should(Equal(before))
		next, _ := mock.queue(runtimeName, "After the restart", "hello again")
		mock.awaitTask(next, 5*time.Minute, func(g Gomega, t multicaTask) {
			g.Expect(t.Status).To(Equal("completed"))
			g.Expect(t.Output).To(ContainSubstring("hello again"))
		})
	})

	It("fails a task whose turn runs past the agent's turn timeout, with the harness's reason", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "patch", "managedagent", "coder", "--type", "merge",
			"-p", `{"spec":{"harness":{"turnTimeoutSeconds":5}}}`))
		Expect(err).NotTo(HaveOccurred())
		// A new issue is a new session, which starts with the patched harness.
		Eventually(func(g Gomega) {
			taskID, _ := mock.queue(runtimeName, "Too slow", "hold this turn mockllm-slow-60")
			failed := mock.awaitTask(taskID, 4*time.Minute, func(g Gomega, t multicaTask) {
				g.Expect(t.Status).To(BeElementOf("failed", "completed"))
			})
			g.Expect(failed.Status).To(Equal("failed"), "%+v", failed)
			g.Expect(failed.Error).To(ContainSubstring("AGENTIDP_TURN_TIMEOUT_SECONDS"))
		}, 10*time.Minute, time.Second).Should(Succeed())
	})
})
