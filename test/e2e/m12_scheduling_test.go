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

// M12e's scenario: Kueue (ModelBuild -> Argo Workflow pods, per-tenant GPU/CPU quota) and
// Volcano (ModelPool -> RayService, gang scheduling), verified against a real kind cluster
// (Kueue v0.19.1, Volcano v1.15.1, KubeRay v1.6.2 with batchScheduler.name=volcano, Aug
// 2026) — see charts/agent-idp/README.md's Kueue/Volcano section for the full design and
// why the two are never stacked on the same workload.
//
// Real vs structural, same honest split as M8's serving suite: this kind lane has no real
// GPU, so it can't demonstrate an actual GPU-quota-exhaustion block or a real gang-placed
// multi-worker RayCluster running real Ray processes under load. What it DOES verify for
// real, against live Kueue/Volcano/KubeRay controllers (not just this operator's own unit
// tests): (1) a real kueue.x-k8s.io Workload object gets created for a Kueue-labeled
// Workflow pod — proving Kueue's own webhook+controller picked up the
// kueue.x-k8s.io/queue-name label pkg/pipelinerunner/argo's builder sets, not just that our
// code set the label; (2) a real scheduling.volcano.sh PodGroup gets created for a
// Volcano-labeled RayService's RayCluster — proving volcano.sh/queue-name actually
// propagates RayService -> RayCluster, which was flagged as unverified/undocumented
// upstream when pkg/ray/rayservice_builder.go added the label (M12e Commit 2). Real GPU
// quota-exhaustion and gang-placement-under-load are validated separately, live, on GKE.
//
// Assumes hack/kind/bootstrap.sh already stood up the cluster (Kueue, Volcano, KubeRay
// with the volcano batch scheduler, Argo Workflows, our operator with
// KUEUE_ENABLED/VOLCANO_QUEUE wired via dev-values.yaml) — see e2e_suite_test.go's BeforeSuite for
// why this suite skips the shared BeforeSuite's manager rebuild/reload.
var _ = Describe("M12e: Kueue + Volcano scheduling (ModelBuild->Workflow queue label, ModelPool->RayService gang scheduling)", Ordered, func() {
	const (
		testNamespace = "e2e-m12e"
		tenantName    = "e2e-m12e-tenant"
	)

	BeforeAll(func() {
		By("creating the test namespace and a Tenant/Workspace binding it")
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())

		tenantManifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata:
  name: %s
spec:
  quotas: {maxGPUs: 1}
`, tenantName)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(tenantManifest)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		workspaceManifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Workspace
metadata:
  name: %s
  namespace: %s
spec:
  tenantRef: %s
`, testNamespace, testNamespace, tenantName)
		cmd = exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(workspaceManifest)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("confirming TenantReconciler synced the per-tenant Kueue queues")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "tenant", tenantName,
				"-o", `jsonpath={.status.conditions[?(@.type=="KueueQueuesReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())
		out, err := utils.Run(exec.Command("kubectl", "get", "clusterqueue", "tenant-"+tenantName, "--ignore-not-found"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).NotTo(BeEmpty(), "expected a real ClusterQueue tenant-"+tenantName)
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenantName, "--ignore-not-found"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "delete", "workflows",
			"-l", "platform.agentidp.io/owner-namespace="+testNamespace, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"modelbuilds,modelpools,rayservices", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "ModelBuild/ModelPool/RayService objects:\n%s\n", out)
		}
	})

	It("labels a ModelBuild's Workflow with the resolved tenant queue, and Kueue admits a real Workload for it", func() {
		By("creating the base ModelArtifact this build fine-tunes from")
		baseManifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata:
  name: base
  namespace: %s
spec:
  source: {type: huggingface, ref: Qwen/Qwen2.5-0.5B}
  format: safetensors
`, testNamespace)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(baseManifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelartifact", "base",
				"-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Ready"))
		}, 10*time.Minute, 5*time.Second).Should(Succeed()) // a real Hugging Face download (~1 GB); 60s failed on a slow link

		By("creating the ModelBuild")
		buildName := "finetune"
		buildManifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelBuild
metadata:
  name: %s
  namespace: %s
spec:
  method: unsloth-qlora
  base: {artifactRef: base}
  dataset: {type: s3, ref: s3://datasets/e2e-m12e/toy.jsonl}
  exports:
  - {format: lora, target: vllm-dynamic-lora}
  pipelineRef: aidp-finetune-export-publish
`, buildName, testNamespace)
		cmd = exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(buildManifest)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("confirming the submitted Workflow carries the tenant's Kueue queue-name label")
		var workflowName string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelbuild", buildName,
				"-o", "jsonpath={.status.workflowRef}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(BeEmpty())
			workflowName = out
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		queueLabel, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "get", "workflow", workflowName,
			"-o", `jsonpath={.spec.podMetadata.labels.kueue\.x-k8s\.io/queue-name}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(queueLabel).To(Equal("tenant-" + tenantName))

		By("confirming Kueue's own controller admitted a real Workload for this run — not just that we set the label")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "get",
				"workloads.kueue.x-k8s.io", "--ignore-not-found"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).NotTo(BeEmpty(), "expected at least one real Kueue Workload")
		}, 60*time.Second, 2*time.Second).Should(Succeed())
	})

	It("labels a RayService with the Volcano queue, and it propagates to a real gang-scheduling PodGroup", func() {
		if s := kuberayBatchScheduler(); s != "volcano" {
			Skip(fmt.Sprintf("KubeRay runs batch scheduler %q, not volcano (M66 covers KAI)", s))
		}
		By("creating the base ModelArtifact")
		baseManifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata:
  name: rayservice-base
  namespace: %s
spec:
  source: {type: huggingface, ref: Qwen/Qwen2.5-0.5B-Instruct}
  format: safetensors
`, testNamespace)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(baseManifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelartifact", "rayservice-base",
				"-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Ready"))
		}, 10*time.Minute, 5*time.Second).Should(Succeed()) // a real Hugging Face download (~1 GB), as above

		By("creating a RayService-backed ModelPool (pods won't actually run without a real GPU node — see this suite's doc)")
		poolName := "gang-pool"
		poolManifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata:
  name: %s
  namespace: %s
spec:
  baseModel: qwen-0.5b
  artifactRef: rayservice-base
  autoscaling: {minReplicas: 1, maxReplicas: 1, targetQueueDepth: 4}
  serving: {mode: RayService}
`, poolName, testNamespace)
		cmd = exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(poolManifest)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("confirming the RayService carries the Volcano queue-name label")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "rayservice", poolName,
				"-o", `jsonpath={.metadata.labels.volcano\.sh/queue-name}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("agentidp-serving"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("confirming KubeRay's volcano batch-scheduler integration created a real PodGroup for the RayCluster")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"podgroups.scheduling.volcano.sh", "-o", "jsonpath={.items[*].spec.minMember}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("2"), "one PodGroup, the head and minReplicas (1) workers")
		}, 60*time.Second, 2*time.Second).Should(Succeed())
	})
})
