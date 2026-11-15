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
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M10b's scenario: a ModelBuild that succeeds against the real aidp-finetune-export-publish
// ClusterWorkflowTemplate publishes one ModelArtifact per spec.exports entry, owned by the
// ModelBuild — and that new ModelArtifact then verifies itself through the ordinary
// ModelArtifactReconciler/aidp-model-onboarding path with no further input, reaching Ready
// on its own via trust-on-first-use (see ModelBuildReconciler.publishExports's doc for why
// provenance.sha256 is deliberately left unset on a build-produced artifact).
//
// Assumes hack/kind/bootstrap.sh already stood up the cluster (Argo Workflows, MinIO, both
// ClusterWorkflowTemplates, our operator with a pipelineRunner wired in) — see
// e2e_suite_test.go's BeforeSuite for why this suite skips the shared BeforeSuite's manager
// rebuild/reload.
var _ = Describe("M10b: fine-tune pipeline (ModelBuild -> aidp-finetune-export-publish -> ModelArtifact)", Ordered, func() {
	const testNamespace = "e2e-m10b"

	BeforeAll(func() {
		By("creating the test namespace")
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "delete", "workflows",
			"-l", "platform.agentidp.io/owner-namespace="+testNamespace, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelartifacts,modelbuilds", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "ModelArtifact/ModelBuild objects:\n%s\n", out)
		}
	})

	waitForPhase := func(kind, name string) string {
		var phase string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kind, name,
				"-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Or(Equal("Ready"), Equal("Failed")))
			phase = out
		}, 5*time.Minute, 3*time.Second).Should(Succeed())
		return phase
	}

	It("publishes ModelArtifacts for a successful build's exports, which then self-verify", func() {
		By("creating the base ModelArtifact this build fine-tunes from")
		baseName := "base"
		baseManifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata:
  name: %s
  namespace: %s
spec:
  source: {type: huggingface, ref: hf-internal-testing/tiny-random-gpt2}
  format: safetensors
`, baseName, testNamespace)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(baseManifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Expect(waitForPhase("modelartifact", baseName)).To(Equal("Ready"))

		By("creating the ModelBuild against the real aidp-finetune-export-publish template")
		buildName := "finetune"
		buildManifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelBuild
metadata:
  name: %s
  namespace: %s
spec:
  method: unsloth-qlora
  base: {artifactRef: %s}
  dataset: {type: s3, ref: s3://datasets/e2e-m10b/toy.jsonl}
  exports:
  - {format: lora, target: vllm-dynamic-lora}
  pipelineRef: aidp-finetune-export-publish
`, buildName, testNamespace, baseName)
		cmd = exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(buildManifest)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Expect(waitForPhase("modelbuild", buildName)).To(Equal("Ready"))

		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelbuild", buildName,
			"-o", `jsonpath={.status.conditions[?(@.type=="TrainingComplete")].reason}`+
				`{"\n"}{.status.exportedArtifactRefs[0]}`))
		Expect(err).NotTo(HaveOccurred())
		lines := strings.Split(out, "\n")
		Expect(lines[0]).To(Equal("BuildSucceeded"))
		exportedArtifact := lines[1]
		Expect(exportedArtifact).To(Equal(buildName + "-export-0"))

		By("confirming the exported ModelArtifact is owned by the ModelBuild")
		ownerName, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelartifact", exportedArtifact,
			"-o", `jsonpath={.metadata.ownerReferences[0].name}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(ownerName).To(Equal(buildName))

		By("confirming the exported ModelArtifact verifies itself via trust-on-first-use, unattended")
		Expect(waitForPhase("modelartifact", exportedArtifact)).To(Equal("Ready"))
		reason, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelartifact", exportedArtifact,
			"-o", `jsonpath={.status.conditions[?(@.type=="Verified")].reason}{"\n"}{.spec.format}`))
		Expect(err).NotTo(HaveOccurred())
		reasonLines := strings.Split(reason, "\n")
		Expect(reasonLines[0]).To(Equal("TrustOnFirstUse"))
		Expect(reasonLines[1]).To(Equal("lora"))
	})

	// Argo prunes finished Workflows (retentionPolicy). A reconciler that then finds no run must
	// not onboard or train again: an operator restart re-reconciles every object.
	It("runs nothing again for finished objects once their Workflows are gone and the operator restarts", func() {
		ownerSel := "platform.agentidp.io/owner-namespace=" + testNamespace
		By("deleting this namespace's finished Workflows, as Argo's retention would")
		_, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "delete", "workflows", "-l", ownerSel, "--wait"))
		Expect(err).NotTo(HaveOccurred())

		By("restarting the operator")
		_, err = utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "rollout", "restart", "deployment/agentidp-controller-manager"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "rollout", "status", "deployment/agentidp-controller-manager", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())

		By("confirming no Workflow is submitted again, and every object keeps its outcome")
		Consistently(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "get", "workflows", "-l", ownerSel, "-o", "name"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "a finished object submitted a new run")
			phases, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelartifacts,modelbuilds",
				"-o", `jsonpath={range .items[*]}{.status.phase}{" "}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.Fields(phases)).To(HaveEach("Ready"))
		}, 90*time.Second, 5*time.Second).Should(Succeed())
	})
})
