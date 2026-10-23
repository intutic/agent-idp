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

// M10a's scenario: ModelArtifactReconciler submitting the aidp-model-onboarding
// ClusterWorkflowTemplate as a real Argo Workflow and gating Verified/LicenseApproved on
// its outputs — verified live against a real kind cluster (Argo Workflows v4.1.1, Aug
// 2026) while building this adapter. This suite pins four real bugs found only by running
// against the live cluster (none caught by pkg/pipelinerunner/argo's own unit tests):
//
//  1. RBAC: the "default" ServiceAccount in agentidp-pipelines (where every Workflow this
//     operator submits runs) had no permission to create/patch workflowtaskresults —
//     quick-start-minimal's own RBAC only covers its "argo" namespace. Every run 403'd.
//  2. Argo's quick-start-minimal ships a default artifactRepository config pointing at a
//     fictional `plugin: {name: test}` driver — any template using
//     outputs.parameters[].valueFrom.path (implemented via the artifact system even for
//     small values) fails with "artifact driver test not found" until repointed at a real
//     S3-compatible backend (this platform's own MinIO).
//  3. A startup race applying MinIO's Deployment and its bucket-creation Job in the same
//     kubectl call: the Job's pod could start before MinIO was accepting connections and
//     burn through backoffLimit before the Deployment's readiness probe unblocked it.
//  4. Argo has no top-level status.outputs field at all — Runner.Outputs originally read
//     "status.outputs.parameters" and silently got an empty map on every real run; real
//     output parameters live at status.nodes[<workflow-name>].outputs.parameters (the
//     entrypoint node's id always equals the Workflow's own metadata.name).
//
// Assumes hack/kind/bootstrap.sh already stood up the cluster (Argo Workflows + the
// agentidp-pipelines namespace + its executor RBAC, MinIO + the "models" bucket, the
// aidp-model-onboarding ClusterWorkflowTemplate, our operator with a pipelineRunner wired
// in) — see e2e_suite_test.go's BeforeSuite for why this suite skips the shared BeforeSuite's
// manager rebuild/reload.
var _ = Describe("M10a: pipelines core (ModelArtifact -> Argo Workflow -> Verified/LicenseApproved)", Ordered, func() {
	const testNamespace = "e2e-m10a"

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

	It("onboards a ModelArtifact with no expected checksum via trust-on-first-use", func() {
		name := "tofu"
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata:
  name: %s
  namespace: %s
spec:
  source: {type: huggingface, ref: hf-internal-testing/tiny-random-gpt2}
  format: safetensors
`, name, testNamespace)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Expect(waitForPhase("modelartifact", name)).To(Equal("Ready"))

		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelartifact", name,
			"-o", `jsonpath={.status.conditions[?(@.type=="Verified")].reason}`+
				`{"\n"}{.status.conditions[?(@.type=="LicenseApproved")].reason}`+
				`{"\n"}{.status.observedSha256}`))
		Expect(err).NotTo(HaveOccurred())
		lines := strings.Split(out, "\n")
		Expect(lines[0]).To(Equal("TrustOnFirstUse"))
		Expect(lines[1]).To(Equal("LicenseAllowed"))
		Expect(lines[2]).To(MatchRegexp(`^[0-9a-f]{64}$`), "the run's manifest sha256 must be recorded")

		By("the artifact now lives in the platform's model store")
		uri, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelartifact", name, "-o", "jsonpath={.status.uri}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(uri).To(Equal("s3://" + objectStoreBucket() + "/" + testNamespace + "/" + name))
	})

	It("verifies an Ollama library model against its registry without copying it", func() {
		name := "ollama-lib"
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata:
  name: %s
  namespace: %s
spec:
  source: {type: ollama, ref: "qwen2.5:0.5b"}
  format: gguf
  provenance:
    licenseGate: {allow: ["apache-2.0"], onViolation: block}
`, name, testNamespace)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Expect(waitForPhase("modelartifact", name)).To(Equal("Ready"))
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelartifact", name,
			"-o", `jsonpath={.status.conditions[?(@.type=="LicenseApproved")].reason}{"\n"}{.status.uri}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Split(out, "\n")).To(Equal([]string{"LicenseAllowed", "ollama://qwen2.5:0.5b"}),
			"the registry manifest's license layer is Apache-2.0 and the engine pulls the model itself")
	})

	It("fails Verified when the expected checksum doesn't match the observed one", func() {
		name := "mismatch"
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata:
  name: %s
  namespace: %s
spec:
  source: {type: huggingface, ref: hf-internal-testing/tiny-random-gpt2}
  format: safetensors
  provenance:
    sha256: "deadbeef-not-the-real-checksum"
`, name, testNamespace)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Expect(waitForPhase("modelartifact", name)).To(Equal("Failed"))

		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelartifact", name,
			"-o", `jsonpath={.status.conditions[?(@.type=="Verified")].reason}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("ChecksumMismatch"))
	})

	It("blocks LicenseApproved when the detected license is not in the allow-list", func() {
		name := "license-block"
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata:
  name: %s
  namespace: %s
spec:
  source: {type: huggingface, ref: hf-internal-testing/tiny-random-gpt2}
  format: safetensors
  provenance:
    licenseGate: {allow: ["apache-2.0"], onViolation: block}
`, name, testNamespace)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Expect(waitForPhase("modelartifact", name)).To(Equal("Failed"))

		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelartifact", name,
			"-o", `jsonpath={.status.conditions[?(@.type=="LicenseApproved")].reason}{"\n"}{.status.conditions[?(@.type=="LicenseApproved")].message}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(HavePrefix("LicenseBlocked\n"))
		Expect(out).To(ContainSubstring(`"unknown"`), "the fixture repo's model card declares no license; that is the real mismatch, not a stubbed one")
	})

	It("cancels the underlying Workflow when the ModelArtifact is deleted mid-run", func() {
		name := "cancel-me"
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata:
  name: %s
  namespace: %s
spec:
  source: {type: huggingface, ref: hf-internal-testing/tiny-random-gpt2}
  format: safetensors
`, name, testNamespace)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		var workflowName string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "get", "workflows",
				"-l", fmt.Sprintf("platform.agentidp.io/owner-namespace=%s,platform.agentidp.io/owner-name=%s",
					testNamespace, name),
				"-o", "jsonpath={.items[0].metadata.name}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(BeEmpty())
			workflowName = out
		}, 20*time.Second, time.Second).Should(Succeed())

		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "modelartifact", name))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "get", "workflow", workflowName,
				"-o", "jsonpath={.spec.shutdown}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Terminate"))
		}, 20*time.Second, time.Second).Should(Succeed())

		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelartifact",
			name, "--ignore-not-found"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(BeEmpty(), "the finalizer must let the object be deleted after cancelling")
	})

	It("submits a ModelBuild against spec.pipelineRef and reports TrainingComplete", func() {
		name := "build"
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelBuild
metadata:
  name: %s
  namespace: %s
spec:
  method: convert
  base: {artifactRef: tofu}
  exports:
  - {format: gguf, target: ollama}
  pipelineRef: aidp-finetune-export-publish
`, name, testNamespace)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Expect(waitForPhase("modelbuild", name)).To(Equal("Ready"))

		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelbuild", name,
			"-o", `jsonpath={.status.conditions[?(@.type=="TrainingComplete")].reason}`+
				`{"\n"}{.status.workflowRef}`))
		Expect(err).NotTo(HaveOccurred())
		lines := strings.Split(out, "\n")
		Expect(lines[0]).To(Equal("BuildSucceeded"))
		Expect(lines[1]).NotTo(BeEmpty())
	})
})
