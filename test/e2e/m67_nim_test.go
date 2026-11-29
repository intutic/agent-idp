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
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M67: an NVIDIA NIM served as a ModelPool on a nim ServingClass, on a GPU (the GKE serving lane
// with WITH_NIM=1: one L4). The NIM image onboards as an oci ModelArtifact, its manifest verified
// on nvcr.io; the pool runs it as a NIMService pinned to that digest, on the pool's GPU; and a
// chat completion comes back from the NIM, directly and through the model router. [gpu]: it
// skips unless the NIM Operator is installed and the NGC Secrets exist, which their owner creates
// (docs/guides/serving-classes.md, NIM): the spec never handles a key, and leaves its namespace,
// which holds them, in place.
var _ = Describe("M67: NIM on a GPU [gpu] (an NVIDIA NIM served as a ModelPool on a nim ServingClass)", Ordered, func() {
	ns := cmp.Or(os.Getenv("E2E_NIM_NAMESPACE"), "e2e-m67")
	image := cmp.Or(os.Getenv("E2E_NIM_IMAGE"), "nvcr.io/nim/meta/llama-3.1-8b-instruct:1.15.5")
	model := cmp.Or(os.Getenv("E2E_NIM_MODEL"), "meta/llama-3.1-8b-instruct")
	const class = "e2e-m67-nim"
	apply := func(manifest string) {
		GinkgoHelper()
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		out, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), out)
	}

	BeforeAll(func() {
		if out, err := utils.Run(exec.Command("kubectl", "get", "crd", "nimservices.apps.nvidia.com", "-o", "name")); err != nil || strings.TrimSpace(out) == "" {
			Skip("NVIDIA's NIM Operator is not installed (the GKE serving lane with WITH_NIM=1)")
		}
		for _, s := range [][2]string{{ns, "ngc-api"}, {ns, "ngc-pull"}, {"agentidp-pipelines", "aidp-oci-registry"}} {
			if _, err := utils.Run(exec.Command("kubectl", "-n", s[0], "get", "secret", s[1], "-o", "name")); err != nil {
				Skip(fmt.Sprintf("Secret %s/%s does not exist: create the NGC Secrets (docs/guides/serving-classes.md, NIM)", s[0], s[1]))
			}
		}
		// The namespace outlives the spec (it holds the owner's NGC Secrets): a probe pod left by an
		// interrupted run has finished its sleep, and applying the same spec would keep it.
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "delete", "pod", curlPodNameM15, "--ignore-not-found", "--wait=true", "--timeout=2m"))
		Expect(err).NotTo(HaveOccurred())
		apply(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ServingClass
metadata: {name: %[3]s}
spec:
  provider: nim
  nim:
    authSecretName: ngc-api
    imagePullSecretName: ngc-pull
    cacheSize: 50Gi
    # The 8B model's full 131072-token context needs 16 GiB of KV cache; the L4 has about 10.
    env: [{name: NIM_MAX_MODEL_LEN, value: "8192"}]
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: nim-llama, namespace: %[1]s}
spec:
  source: {type: oci, ref: %[2]q}
  format: image
---
apiVersion: v1
kind: Pod
metadata: {name: %[4]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"]}
`, ns, image, class, curlPodNameM15))
		By("the NIM image onboards: its manifest verified on nvcr.io with the registry Secret")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelartifact", "nim-llama", "-o", "jsonpath={.status.phase} {.status.uri}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(MatchRegexp(`^Ready oci://.+@sha256:[0-9a-f]{64}$`))
		}, 10*time.Minute, 10*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpools,nimservices.apps.nvidia.com,pods", "-o", "wide"))
			pool, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpool", "nim", "-o",
				`jsonpath={range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}`))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\npool:\n%s\n", out, pool)
		}
		// The namespace holds the owner's NGC Secrets: only what the spec made goes.
		_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "modelpool", "nim", "nim-share", "qwen-share", "--ignore-not-found", "--wait=true", "--timeout=5m"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "modelartifact", "qwen", "--ignore-not-found"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "servingclass", class+"-share", "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "modelartifact", "nim-llama", "--ignore-not-found"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "pod", curlPodNameM15, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "servingclass", class, "--ignore-not-found", "--wait=false"))
	})

	It("serves a chat completion from the NIM on the pool's GPU, directly and through the router", func() {
		apply(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: nim, namespace: %s}
spec:
  baseModel: %s
  artifactRef: nim-llama
  autoscaling: {minReplicas: 1, maxReplicas: 1}
  serving: {mode: Standalone, className: %s}
  hardware: {accelerator: gpu-l4, count: 1}
`, ns, model, class))
		By("the NIM downloads its model and goes Ready (tens of minutes on a first run)")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpool", "nim",
				"-o", `jsonpath={.status.conditions[?(@.type=="Serving")].status}|{.status.conditions[?(@.type=="Serving")].reason}|{.status.conditions[?(@.type=="Serving")].message}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(ContainSubstring("UnsupportedOnNIM"))
			g.Expect(out).To(HavePrefix("True|"), out)
		}, 45*time.Minute, 30*time.Second).Should(Succeed())
		image, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "app=nim", "-o", "jsonpath={.items[0].spec.containers[0].image}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(image).To(MatchRegexp(`@sha256:[0-9a-f]{64}$`), "the NIM runs the digest onboarding verified")

		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"Say hello in one word."}],"max_tokens":16}`, model)
		By("a chat completion straight from the NIM's Service")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "120",
				fmt.Sprintf("http://nim.%s.svc.cluster.local:8000/v1/chat/completions", ns), "-H", "Content-Type: application/json", "-d", body))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring(`"choices"`), out)
		}, 5*time.Minute, 15*time.Second).Should(Succeed())

		By("and through the model router, by the pool's router name")
		name, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpool", "nim", "-o", "jsonpath={.status.liteLLMModelName}"))
		Expect(err).NotTo(HaveOccurred())
		if strings.TrimSpace(name) == "" {
			Skip("this lane runs no model router (RouterDisabled): the NIM answered directly")
		}
		master, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "get", "secret", "litellm-master-key", "-o", "jsonpath={.data.key}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(master).NotTo(BeEmpty())
		routed := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"Say hello in one word."}],"max_tokens":16}`, strings.TrimSpace(name))
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "-n", ns, "exec", "-i", curlPodNameM15, "--", "sh", "-c",
				`key="$(base64 -d)"; curl -sS -m 120 http://litellm.agentidp-system.svc.cluster.local:4000/v1/chat/completions `+
					`-H "Authorization: Bearer ${key}" -H "Content-Type: application/json" -d '`+routed+`'`)
			cmd.Stdin = strings.NewReader(strings.TrimSpace(master))
			out, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring(`"choices"`), out)
		}, 5*time.Minute, 15*time.Second).Should(Succeed())
	})

	It("runs the NIM on a KAI share of the GPU beside a vLLM pool, each held to its share", func() {
		env, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "get", "deploy", "agentidp-controller-manager", "-o",
			`jsonpath={.spec.template.spec.containers[0].env[?(@.name=="KAI_GPU_SHARING_MODE")].value}`))
		if strings.TrimSpace(env) != "HamiCore" {
			Skip("KAI does not cap shared GPU memory here (the GKE lane with GPU_MODE=kai and WITH_NIM=1, KAI_GPU_SHARING_MODE HamiCore)")
		}
		By("the whole-GPU NIM makes way")
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "delete", "modelpool", "nim", "--ignore-not-found", "--wait=true", "--timeout=10m"))
		Expect(err).NotTo(HaveOccurred())
		// 0.85 of the L4 holds the 8B model's 16 GiB of weights and a short context's KV cache; the
		// 0.5B model takes the rest.
		apply(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ServingClass
metadata: {name: %[3]s-share}
spec:
  provider: nim
  nim:
    authSecretName: ngc-api
    imagePullSecretName: ngc-pull
    cacheSize: 50Gi
    env: [{name: NIM_MAX_MODEL_LEN, value: "2048"}]
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: qwen, namespace: %[1]s}
spec:
  source: {type: huggingface, ref: Qwen/Qwen2.5-0.5B-Instruct}
  format: safetensors
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: nim-share, namespace: %[1]s}
spec:
  baseModel: %[2]s
  artifactRef: nim-llama
  autoscaling: {minReplicas: 1, maxReplicas: 1}
  serving: {mode: Standalone, className: %[3]s-share}
  hardware: {accelerator: gpu-l4, count: 1, fractional: kai, gpuFraction: "0.85"}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: qwen-share, namespace: %[1]s}
spec:
  baseModel: qwen-share
  artifactRef: qwen
  autoscaling: {minReplicas: 1, maxReplicas: 1, targetQueueDepth: 4}
  serving: {mode: Standalone, engine: vllm}
  storage: {cache: {size: 5Gi}}
  hardware: {accelerator: gpu-l4, count: 1, fractional: kai, gpuFraction: "0.15"}
`, ns, model, class))
		for _, p := range []string{"nim-share", "qwen-share"} {
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpool", p,
					"-o", `jsonpath={.status.conditions[?(@.type=="Serving")].status}|{.status.conditions[?(@.type=="Serving")].message}`))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(HavePrefix("True|"), out)
			}, 45*time.Minute, 30*time.Second).Should(Succeed())
		}
		By("both on the one GPU's node, the NIM with KAI's fraction and HAMi-core's memory cap")
		nodeOf := func(selector string) string {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", selector, "-o", "jsonpath={.items[0].spec.nodeName}"))
			Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(out)
		}
		Expect(nodeOf("app=nim-share")).To(Equal(nodeOf("app=qwen-share-standalone")))
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "app=nim-share", "-o",
			`jsonpath={.items[0].metadata.name}|{.items[0].metadata.annotations.gpu-fraction}|{.items[0].spec.containers[0].resources.limits.nvidia\.com/gpu}`))
		Expect(err).NotTo(HaveOccurred())
		parts := strings.Split(strings.TrimSpace(out), "|")
		Expect(parts).To(HaveLen(3))
		Expect(parts[1:]).To(Equal([]string{"0.85", ""}), "KAI's fraction, and no whole GPU")
		Expect(hamiCapped(ns, parts[0])).To(Succeed())

		By("each answers")
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"Say hello in one word."}],"max_tokens":16}`, model)
		qwen := `{"model":"qwen-share","messages":[{"role":"user","content":"Say hello in one word."}],"max_tokens":16}`
		for url, b := range map[string]string{
			fmt.Sprintf("http://nim-share.%s.svc.cluster.local:8000/v1/chat/completions", ns):             body,
			fmt.Sprintf("http://qwen-share-standalone.%s.svc.cluster.local:8000/v1/chat/completions", ns): qwen,
		} {
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "120", url,
					"-H", "Content-Type: application/json", "-d", b))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(ContainSubstring(`"choices"`), out)
			}, 5*time.Minute, 15*time.Second).Should(Succeed())
		}
	})
})

// hamiCapped checks that pod's first container runs under HAMi-core with the GPU memory cap KAI
// set for its share: CUDA_DEVICE_MEMORY_LIMIT in its environment, libvgpu preloaded.
func hamiCapped(ns, pod string) error {
	out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", pod, "--", "sh", "-c",
		`printf '%s|' "$CUDA_DEVICE_MEMORY_LIMIT"; cat /etc/ld.so.preload`))
	if err != nil {
		return err
	}
	// Multi-container pods add kubectl's "Defaulted container" line (stderr) first: match a line.
	if !regexp.MustCompile(`(?m)^[0-9]+m\|.*libvgpu`).MatchString(out) {
		return fmt.Errorf("pod %s/%s is not capped by HAMi-core: %q", ns, pod, out)
	}
	return nil
}
