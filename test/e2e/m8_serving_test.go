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
// e2e_suite_test.go's BeforeSuite for why this suite skips the shared BeforeSuite's manager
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
			// One kind per call: a cluster without KubeRay (the GKE serving lane) serves no
			// rayservices, and a combined get would print nothing at all.
			for _, kind := range []string{"modelpools", "modelartifacts", "rayservices", "pods", "pvc", "events"} {
				out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kind, "-o", "yaml"))
				_, _ = fmt.Fprintf(GinkgoWriter, "%s:\n%s\n", kind, out)
			}
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "logs", "-l", "app.kubernetes.io/component=standalone",
				"--all-containers", "--tail=40", "--prefix"))
			_, _ = fmt.Fprintf(GinkgoWriter, "serving pod logs:\n%s\n", out)
		}
	})

	// applyVerifiedArtifact onboards a real artifact through the pipeline (images/model-onboard):
	// the structural specs use a tiny repo; the real-token specs a real model.
	applyVerifiedArtifact := func(name, sourceType, ref, format string) {
		manifest := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata:
  name: %s
  namespace: %s
spec:
  source: {type: %s, ref: %q}
  format: %s
`, name, testNamespace, sourceType, ref, format)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelartifact", name,
				"-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Ready"))
		}, 10*time.Minute, 5*time.Second).Should(Succeed())
	}
	tinyArtifact := func(name string) {
		applyVerifiedArtifact(name, "huggingface", "hf-internal-testing/tiny-random-gpt2", "safetensors")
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
		tinyArtifact(artifactName)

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
			// Ray Serve LLM loads the onboarded artifact from the platform's model store, not
			// from Hugging Face: the model source is the artifact's status.uri (Slice F).
			g.Expect(out).To(ContainSubstring("model_source: s3://" + objectStoreBucket() + "/" + testNamespace + "/" + artifactName))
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
		tinyArtifact(artifactName)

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
  harness: {type: Custom, image: %s}
  model: {backend: VLLM, modelPoolRef: %s, hardware: {accelerator: none}}
`, testNamespace, e2eImage("harness-echo"), poolName)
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
		applyVerifiedArtifact(artifactName, "huggingface", "Qwen/Qwen2.5-0.5B-Instruct", "safetensors")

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
  storage: {cache: {size: 5Gi}}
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

		By("confirming the weights came from the model store into the pool's cache PVC, not from the internet")
		synced, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pods", "-l", "app="+poolName+"-standalone",
			"-o", `jsonpath={.items[0].status.initContainerStatuses[?(@.name=="model-sync")].state.terminated.reason}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(synced).To(Equal("Completed"))
		pvc, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pvc", poolName+"-cache", "-o", "jsonpath={.status.phase}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(pvc).To(Equal("Bound"))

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

	// Slice D's gate, and the one real-token path a laptop kind cluster runs on every nightly:
	// an Ollama pool (qwen2.5:0.5b from the Ollama library, ~400 MB, seconds to pull) becomes
	// Serving, registers itself in LiteLLM as pool-<ns>-<name>, and a sandboxed agent pinned to
	// it (spec.model.backend=Ollama, modelPoolRef) answers through the gateway with tokens the
	// model generated — through its guardian sidecar and the router, like any provider model.
	It("[nightly] serves an agent's calls from an Ollama ModelPool through the router (backend=Ollama, modelPoolRef)", func() {
		const (
			gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
			artifactName    = "ollama-artifact"
			poolName        = "ollama-pool"
			agentName       = "ollama-agent"
			policyName      = "ollama-guardrails"
		)
		applyVerifiedArtifact(artifactName, "ollama", "qwen2.5:0.5b", "gguf")

		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata:
  name: %s
  namespace: %s
spec:
  baseModel: qwen-0.5b
  artifactRef: %s
  quantization: gguf
  autoscaling: {minReplicas: 1, maxReplicas: 1, targetQueueDepth: 4}
  serving: {mode: Standalone, engine: ollama}
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata:
  name: %s
  namespace: %s
spec:
  dlp:
    secrets: true
    action: redact
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: Custom
    image: %s
    systemMessage: "Answer in one short sentence."
  sandbox:
    enabled: true
  model:
    backend: Ollama
    modelPoolRef: %s
  guardrails:
    policyRef: %s
`, poolName, testNamespace, artifactName, policyName, testNamespace, agentName, testNamespace, e2eImage("harness-chat"), poolName, policyName))

		By("the agent reports it is waiting on the pool, not an error")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", `jsonpath={.status.conditions[?(@.type=="ModelReady")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(SatisfyAny(Equal("ModelPoolNotServing"), Equal("ModelPoolNotRegistered"), Equal("ModelConfigAccepted")))
		}, 60*time.Second, 2*time.Second).Should(Succeed())

		By("waiting for Ollama to pull the model and the pool to register in the router")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "modelpool", poolName,
				"-o", `jsonpath={.status.conditions[?(@.type=="Serving")].status}{"/"}{.status.conditions[?(@.type=="RouterRegistered")].status}{"/"}{.status.liteLLMModelName}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True/True/pool-" + testNamespace + "-" + poolName))
		}, 10*time.Minute, 10*time.Second).Should(Succeed())

		By("the agent becomes ModelReady against the pool's router name and its sandbox comes up")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", `jsonpath={.status.conditions[?(@.type=="ModelReady")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("ModelConfigAccepted"))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		endpoint := waitForGatewayEndpointM15(testNamespace, agentName, gatewayEndpoint)
		modelEnv, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pod", agentName+"-sandbox",
			"-o", `jsonpath={.spec.containers[?(@.name=="harness")].env[?(@.name=="AGENTIDP_MODEL_NAME")].value}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(modelEnv).To(Equal("pool-"+testNamespace+"-"+poolName), "the harness must request the pool's router name")

		By("a turn through the gateway comes back with tokens the model generated, not an echo")
		// curlGatewayM15 drives its requests through this namespace's persistent curl pod.
		applyManifestM15(fmt.Sprintf(`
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
`, curlPodNameM15, testNamespace))
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=60s"))
		Expect(err).NotTo(HaveOccurred())
		// Not curlGatewayM15: its 10 s client timeout fits an echo, not a real model turn — a
		// 0.5B model on two kind CPUs takes seconds to load on its first request and then to
		// generate, all inside one gateway request. The turn gets minutes and is retried.
		turn := `{"jsonrpc":"2.0","id":"1","method":"message/send",` +
			`"params":{"message":{"role":"user","parts":[{"kind":"text","text":"Reply with the single word: pineapple"}],"messageId":"m1"}}}`
		script := fmt.Sprintf(`curl -sS -m 240 -X POST %s `+gatewayAuthShell()+` -H "Content-Type: application/json" -d '%s'`, endpoint, turn)
		var reply string
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "sh", "-c", script))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring(`"result"`), out)
			reply = out
		}, 6*time.Minute, 5*time.Second).Should(Succeed())
		Expect(reply).NotTo(ContainSubstring("mockllm-echo"), "the answer must come from the Ollama pool, not the mockllm double")
		// The evidence the pool generated it is Ollama's own access log, not the wording: a 0.5B
		// model at Ollama's default temperature does not always obey "reply with the single word"
		// (a full e2e run got "banana" back for "pineapple", through the same pool and router).
		var parsed struct {
			Result struct {
				Parts []struct{ Text string } `json:"parts"`
			} `json:"result"`
		}
		Expect(json.Unmarshal([]byte(reply), &parsed)).To(Succeed(), reply)
		Expect(parsed.Result.Parts).NotTo(BeEmpty(), reply)
		Expect(strings.TrimSpace(parsed.Result.Parts[0].Text)).NotTo(BeEmpty(), reply)
		ollamaLog, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "logs", "deployment/"+poolName+"-standalone"))
		Expect(err).NotTo(HaveOccurred())
		Expect(ollamaLog).To(MatchRegexp(`\| 200 \|.*POST\s+"/(v1/chat/completions|api/chat)"`),
			"Ollama must have served the turn's chat completion")

		By("deleting the agent then the pool deregisters the router model")
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", agentName, "--wait=true", "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "modelpool", poolName, "--wait=true", "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})
})
