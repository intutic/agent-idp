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
	"regexp"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M66b: KAI Scheduler shares one GPU between pools (hardware.fractional kai). On the GKE serving
// lane with GPU_MODE=kai (one L4, NVIDIA's GPU Operator on CDI, KAI with GPU sharing, the operator
// at kai.enabled): two vLLM pools of half a GPU each run on the one L4 and both answer, KAI holding
// the GPU with a reservation pod, and where KAI caps shared memory (HamiCore) each sees only its
// half; a third asking for more than is left waits, and says why. [gpu]:
// it skips unless KAI schedules serving pods and a node has a GPU.
var _ = Describe("M66b: KAI GPU sharing [gpu] (two pools on halves of one GPU)", Ordered, func() {
	const ns = "e2e-m66b"
	pools := []string{"half-a", "half-b"}
	pool := func(name, fraction string) string {
		return fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: %s, namespace: %s}
spec:
  baseModel: %s
  artifactRef: qwen
  autoscaling: {minReplicas: 1, maxReplicas: 1, targetQueueDepth: 4}
  serving: {mode: Standalone, engine: vllm}
  storage: {cache: {size: 5Gi}}
  hardware: {accelerator: gpu-l4, count: 1, fractional: kai, gpuFraction: %q}
`, name, ns, name, fraction)
	}
	apply := func(manifest string) {
		GinkgoHelper()
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		out, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), out)
	}
	podOf := func(name, jsonpath string) string {
		GinkgoHelper()
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "app="+name+"-standalone", "-o", "jsonpath="+jsonpath))
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}

	BeforeAll(func() {
		env, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "get", "deploy", "agentidp-controller-manager", "-o",
			`jsonpath={.spec.template.spec.containers[0].env[?(@.name=="SERVING_SCHEDULER")].value}`))
		if err != nil || strings.TrimSpace(env) != "kai" {
			Skip("serving pods are not scheduled by KAI here (the GKE serving lane with GPU_MODE=kai)")
		}
		gpus, _ := utils.Run(exec.Command("kubectl", "get", "nodes", "-o", `jsonpath={range .items[*]}{.status.allocatable.nvidia\.com/gpu}{" "}{end}`))
		if !strings.ContainsAny(gpus, "123456789") {
			Skip("no node advertises nvidia.com/gpu")
		}
		_, _ = utils.Run(exec.Command("kubectl", "create", "ns", ns))
		apply(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: qwen, namespace: %s}
spec:
  source: {type: huggingface, ref: Qwen/Qwen2.5-0.5B-Instruct}
  format: safetensors
`, ns))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelartifact", "qwen", "-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Ready"))
		}, 15*time.Minute, 10*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpools,pods", "-o", "wide"))
			events, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "events", "--sort-by=.lastTimestamp"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nevents:\n%s\n", out, events)
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
	})

	It("runs two half-GPU pools on the one GPU, each answering, KAI holding the GPU", func() {
		for _, name := range pools {
			apply(pool(name, "0.5"))
		}
		By("both pools serve (the vLLM GPU image and the model take minutes on a fresh node)")
		for _, name := range pools {
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpool", name,
					"-o", `jsonpath={.status.conditions[?(@.type=="Serving")].status}|{.status.conditions[?(@.type=="Serving")].message}`))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(HavePrefix("True|"), out)
			}, 30*time.Minute, 15*time.Second).Should(Succeed())
		}

		By("on the same node, which has one GPU, neither pod requesting it whole")
		node := podOf(pools[0], "{.items[0].spec.nodeName}")
		Expect(node).NotTo(BeEmpty())
		Expect(podOf(pools[1], "{.items[0].spec.nodeName}")).To(Equal(node))
		gpus, err := utils.Run(exec.Command("kubectl", "get", "node", node, "-o", `jsonpath={.status.allocatable.nvidia\.com/gpu}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(gpus)).To(Equal("1"))
		for _, name := range pools {
			Expect(podOf(name, `{.items[0].spec.containers[0].resources.limits.nvidia\.com/gpu}`)).To(BeEmpty(), name)
			Expect(podOf(name, `{.items[0].metadata.annotations.gpu-fraction}`)).To(Equal("0.5"), name)
			Expect(podOf(name, "{.items[0].spec.schedulerName}")).To(Equal("kai-scheduler"), name)
		}
		reservations, err := utils.Run(exec.Command("kubectl", "-n", "kai-resource-reservation", "get", "pods",
			"--field-selector", "spec.nodeName="+node, "-o", "name"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(reservations)).NotTo(BeEmpty(), "KAI reserves the shared GPU with a pod of its own")

		mode, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "get", "deploy", "agentidp-controller-manager", "-o",
			`jsonpath={.spec.template.spec.containers[0].env[?(@.name=="KAI_GPU_SHARING_MODE")].value}`))
		if strings.TrimSpace(mode) == "HamiCore" {
			By("each pod's GPU memory is capped at its share (HAMi-core): CUDA reports half the GPU")
			mib, err := utils.Run(exec.Command("kubectl", "get", "node", node, "-o", `jsonpath={.metadata.labels.nvidia\.com/gpu\.memory}`))
			Expect(err).NotTo(HaveOccurred())
			physical, err := strconv.ParseFloat(strings.TrimSpace(mib), 64)
			Expect(err).NotTo(HaveOccurred(), "GPU feature discovery labels the node with its GPU memory")
			for _, name := range pools {
				pod := podOf(name, "{.items[0].metadata.name}")
				Expect(hamiCapped(ns, pod)).To(Succeed())
				out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", pod, "--", "python3", "-c",
					"import torch; print(torch.cuda.mem_get_info()[1] // 2**20)"))
				Expect(err).NotTo(HaveOccurred(), out)
				// HAMi-core logs its own lines to stdout around the figure.
				figure := regexp.MustCompile(`(?m)^[0-9]+$`).FindString(out)
				total, err := strconv.ParseFloat(figure, 64)
				Expect(err).NotTo(HaveOccurred(), out)
				Expect(total).To(BeNumerically("<=", 0.55*physical), "%s sees %v of %v MiB", name, total, physical)
			}
		}

		By("each pool answers a chat completion")
		for _, name := range pools {
			body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"Say hello in exactly 3 words."}],"max_tokens":20}`, name)
			script := fmt.Sprintf(`curl -sS -m 120 -X POST http://%s-standalone.%s.svc.cluster.local:8000/v1/chat/completions -H "Content-Type: application/json" -d '%s'`,
				name, ns, body)
			curl := "e2e-m66b-curl-" + name
			_, err := utils.Run(exec.Command("kubectl", "run", curl, "-n", ns, "--image=curlimages/curl:8.11.1", "--restart=Never", "--command", "--", "sh", "-c", script))
			Expect(err).NotTo(HaveOccurred())
			Eventually(func(g Gomega) {
				logs, err := utils.Run(exec.Command("kubectl", "-n", ns, "logs", curl))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(logs).To(ContainSubstring(`"role":"assistant"`))
			}, 3*time.Minute, 5*time.Second).Should(Succeed())
		}
	})

	It("holds a pool asking for more of the GPU than is left, and says why", func() {
		apply(pool("too-big", "0.6"))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpool", "too-big",
				"-o", `jsonpath={.status.conditions[?(@.type=="Serving")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Unschedulable"))
		}, 5*time.Minute, 10*time.Second).Should(Succeed())
		Expect(podOf("too-big", "{.items[0].status.phase}")).To(Equal("Pending"))
	})
})
