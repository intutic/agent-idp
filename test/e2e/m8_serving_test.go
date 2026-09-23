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
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M8's scenario: ModelPoolReconciler gating on its referenced ModelArtifact, then
// dispatching to either the RayService (pkg/ray) or Standalone vLLM (pkg/backends/
// vllmstandalone) backend per spec.serving.mode — verified live against a real kind
// cluster (KubeRay v1.6.2, vLLM v0.27.1, Aug 2026) while building this adapter. This suite
// pins four real bugs found only by running against the live cluster (none caught by the
// pkg/ray or pkg/backends/vllmstandalone unit suites, which stayed at 83%/100% coverage
// throughout — all four are about real upstream runtime behavior, not this adapter's own
// logic):
//
//  1. unstructured.SetNestedMap panics on int32 ("cannot deep copy int32") — Go's int32
//     isn't a value unstructured.Unstructured accepts; ModelPoolAutoscaling's int32
//     fields had to be widened to int64 explicitly before going into the RayService's
//     worker group spec.
//  2. KubeRay v1.6.2's RayService has no status.serviceStatus string field at all — this
//     reconciler originally assumed one (based on older KubeRay docs); real readiness is
//     a standard status.conditions[] entry with type "Ready", verified against a real
//     RayService object's status.
//  3. vLLM's multiprocess engine needs real shared memory: with no /dev/shm volume,
//     Kubernetes' default 64MiB tmpfs is too small ("Insufficient space in /dev/shm: 160
//     MiB required, 64 MiB free"), even for a 0.5B model on CPU.
//  4. vLLM's CPU backend's default memory-sizing flag (--gpu-memory-utilization — yes,
//     that name, even on CPU) computes its target against the NODE's total physical
//     memory, not the container's cgroup limit — not portable across hosts, and it
//     OOMKilled even after capping the fraction. --kv-cache-memory-bytes (an absolute
//     budget) fixed it; the container's own memory limit needed widening from 4Gi to 8Gi
//     to hold vLLM's own process/weights/compile-cache overhead on top of that budget.
//
// The Standalone scenario is the plan's designated "nightly" e2e tier, not a "goldens"
// PR-tier check: it downloads a real ~1GiB Hugging Face model and waits for vLLM's CPU
// JIT compilation, which took 5-13 minutes across repeated live runs — hence the long
// Eventually timeout below. The RayService scenario only verifies the CR's structural
// shape and that KubeRay accepts/starts reconciling it (real Ray processes, a real
// RayCluster) — actual LLM serving over Ray needs a Ray+vLLM image with GPU-class
// resources this suite doesn't have, explicitly deferred to M12 per the plan.
//
// Assumes hack/kind/bootstrap.sh already stood up the cluster (KubeRay operator, our
// operator with RAY_SERVE_IMAGE/RAY_VERSION/VLLM_STANDALONE_IMAGE wired) — see
// m4_kagent_test.go's doc for why this suite skips the shared BeforeSuite's manager
// rebuild/reload.
var _ = Describe("M8: serving (ModelPool -> RayService/Standalone vLLM)", Ordered, func() {
	const testNamespace = "e2e-m8"

	BeforeAll(func() {
		By("creating the test namespace")
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"modelpools,modelartifacts,rayservices", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "ModelPool/ModelArtifact/RayService objects:\n%s\n", out)
		}
	})

	applyVerifiedArtifact := func(name string) {
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata:
  name: %s
  namespace: %s
spec:
  source: {type: huggingface, ref: Qwen/Qwen2.5-0.5B-Instruct}
  format: safetensors
`, name, testNamespace)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelartifact", name,
				"-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Ready"))
		}, 60*time.Second, 2*time.Second).Should(Succeed())
	}

	It("blocks RayService creation until the referenced ModelArtifact is Verified/LicenseApproved", func() {
		poolName := "no-artifact-pool"
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata:
  name: %s
  namespace: %s
spec:
  baseModel: qwen-0.5b
  artifactRef: does-not-exist
  autoscaling: {minReplicas: 1, maxReplicas: 1, targetQueueDepth: 4}
  serving: {mode: RayService}
`, poolName, testNamespace)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelpool", poolName,
				"-o", `jsonpath={.status.conditions[?(@.type=="ArtifactReady")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("ArtifactNotFound"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "rayservice",
			poolName, "--ignore-not-found"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(BeEmpty(), "no RayService should be built while the artifact gate is closed")
	})

	It("builds a real RayService once verified, and KubeRay actually starts reconciling it", func() {
		artifactName := "ray-artifact"
		applyVerifiedArtifact(artifactName)

		poolName := "ray-pool"
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata:
  name: %s
  namespace: %s
spec:
  baseModel: qwen-0.5b
  artifactRef: %s
  autoscaling: {minReplicas: 1, maxReplicas: 1, targetQueueDepth: 4}
  serving: {mode: RayService}
`, poolName, testNamespace, artifactName)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("confirming the RayService carries our rendered serveConfigV2")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "rayservice", poolName,
				"-o", "jsonpath={.spec.serveConfigV2}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("Qwen/Qwen2.5-0.5B-Instruct"))
			g.Expect(out).To(ContainSubstring("ray.serve.llm:build_openai_app"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("confirming KubeRay actually starts reconciling it (a real RayCluster, real Ray pods)")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "rayclusters",
				"--no-headers", "--ignore-not-found"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).NotTo(BeEmpty(), "KubeRay should have created a RayCluster for this RayService")
		}, 60*time.Second, 3*time.Second).Should(Succeed())

		By("confirming the ModelPool reflects the RayService's real status.conditions, not a stuck Unknown")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelpool", poolName,
				"-o", `jsonpath={.status.conditions[?(@.type=="Serving")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(BeElementOf("True", "False"),
				"once KubeRay reports any Ready condition, this must not stay Unknown forever")
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("blocks a ModelPool's deletion while a ManagedAgent still references it (PoolInUse)", func() {
		artifactName := "inuse-artifact"
		applyVerifiedArtifact(artifactName)

		poolName := "inuse-pool"
		poolManifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata:
  name: %s
  namespace: %s
spec:
  baseModel: qwen-0.5b
  artifactRef: %s
  autoscaling: {minReplicas: 1, maxReplicas: 1, targetQueueDepth: 4}
  serving: {mode: RayService}
`, poolName, testNamespace, artifactName)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(poolManifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		agentManifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: consumer
  namespace: %s
spec:
  harness: {type: Custom, image: ghcr.io/intutic/harness-echo:dev}
  model: {backend: VLLM, modelPoolRef: %s, hardware: {accelerator: none}}
`, testNamespace, poolName)
		cmd = exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(agentManifest)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "modelpool", poolName, "--wait=false"))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelpool", poolName,
				"-o", `jsonpath={.status.conditions[?(@.type=="Serving")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("PoolInUse"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", "consumer"))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelpool",
				poolName, "--ignore-not-found"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "the pool should finish deleting once no ManagedAgent references it")
		}, 30*time.Second, 2*time.Second).Should(Succeed())
	})

	// This is the plan's "nightly" e2e tier, not a PR-tier goldens check: a real ~1GiB
	// Hugging Face download plus vLLM's CPU JIT compilation took 5-13 minutes across
	// repeated live runs while building this adapter — hence the long timeout.
	//
	// M8b parameterised it over serving engines. E2E_SERVING_ENGINE (default vllm) picks the
	// engine, E2E_SERVING_ACCELERATOR (default none) sets spec.hardware for a GPU lane. The
	// SGLang engine has no arm64 CPU image, so on a kind cluster that is not amd64 the sglang
	// run skips instead of failing on an unpullable image; the GKE L4 lane runs both engines
	// (docs/lanes/live-gke-lanes.md).
	It("[nightly] serves real tokens from a Standalone Deployment (engine from E2E_SERVING_ENGINE)", func() {
		engine := os.Getenv("E2E_SERVING_ENGINE")
		if engine == "" {
			engine = "vllm"
		}
		accelerator := os.Getenv("E2E_SERVING_ACCELERATOR")
		if engine == "sglang" && accelerator == "" && runtime.GOARCH != "amd64" {
			Skip("SGLang's CPU engine ships as an amd64-only image (lmsysorg/sglang:*-xeon); this host is " + runtime.GOARCH)
		}
		port := "8000"
		if engine == "sglang" {
			port = "30000"
		}
		hardware := ""
		if accelerator != "" {
			hardware = fmt.Sprintf("  hardware: {accelerator: %s, count: 1}\n", accelerator)
		}

		artifactName := "standalone-artifact"
		applyVerifiedArtifact(artifactName)

		poolName := "standalone-pool"
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata:
  name: %s
  namespace: %s
spec:
  baseModel: qwen-0.5b
  artifactRef: %s
  autoscaling: {minReplicas: 1, maxReplicas: 1, targetQueueDepth: 4}
  serving: {mode: Standalone, engine: %s}
%s`, poolName, testNamespace, artifactName, engine, hardware)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("waiting for the " + engine + " pod to download+load the real model and finish warmup")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pods",
				"-l", "app="+poolName+"-standalone",
				"-o", "jsonpath={.items[0].status.containerStatuses[0].ready}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("true"))
		}, 15*time.Minute, 15*time.Second).Should(Succeed())

		By("confirming ModelPool.status reflects the real ready Deployment")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelpool", poolName,
				"-o", `jsonpath={.status.conditions[?(@.type=="Serving")].status}{"\n"}{.status.headReady}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True\ntrue"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("round-tripping a real chat completion and getting real generated tokens back")
		endpoint := fmt.Sprintf("http://%s-standalone.%s.svc.cluster.local:%s/v1/chat/completions", poolName, testNamespace, port)
		script := fmt.Sprintf(`curl -sS -X POST %s -H "Content-Type: application/json" `+
			`-d '{"model":"qwen-0.5b","messages":[{"role":"user","content":"Say hello in exactly 3 words."}],"max_tokens":20}'`,
			endpoint)
		out, err := utils.Run(exec.Command("kubectl", "run", "e2e-m8-curl", "-n", testNamespace,
			"--image=curlimages/curl:latest", "--restart=Never", "--command", "--", "sh", "-c", script))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "pod", "e2e-m8-curl", "--ignore-not-found"))
		})
		Eventually(func(g Gomega) {
			logs, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "logs", "e2e-m8-curl"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(logs).To(ContainSubstring(`"role":"assistant"`))
			g.Expect(logs).To(ContainSubstring(`"finish_reason":"stop"`))
		}, 30*time.Second, 2*time.Second).Should(Succeed())
		_ = out
	})
})
