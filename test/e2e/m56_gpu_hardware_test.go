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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M56: a ModelPool's hardware on a real GPU node — the GKE GPU lane (docs/lanes/live-gke-lanes.md).
// E2E_GPU_MODE says what the lane's one L4 node pool offers: whole (the device plugin, the
// default), timeslice or mps (a GKE node pool with that gpu-sharing-strategy and two clients per
// GPU), or dra (NVIDIA's DRA driver, the operator at gpuAllocation dra). Ollama serves: its CUDA
// build reports the GPU it found, and two small models fit one L4. Skips without a GPU node.
var _ = Describe("M56: GPU model, sharing and DRA on a real GPU node", Ordered, func() {
	const ns = "e2e-m56"
	mode := os.Getenv("E2E_GPU_MODE")
	if mode == "" {
		mode = "whole"
	}
	fractional := map[string]string{"timeslice": "timeslice", "mps": "mps"}[mode]
	if fractional == "" {
		fractional = "none"
	}
	pool := func(name, accelerator, frac string) {
		GinkgoHelper()
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: %s, namespace: %s}
spec:
  baseModel: qwen-0.5b
  artifactRef: gpu-artifact
  quantization: gguf
  autoscaling: {minReplicas: 1, maxReplicas: 1, targetQueueDepth: 4}
  serving: {mode: Standalone, engine: ollama}
  hardware: {accelerator: %s, fractional: %s, count: 1}
`, name, ns, accelerator, frac))
		out, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), out)
	}
	podOf := func(g Gomega, name, field string) string {
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "app="+name+"-standalone", "-o", "jsonpath={range .items[*]}{"+field+"}{end}"))
		g.Expect(err).NotTo(HaveOccurred())
		return out
	}
	serves := func(name string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			g.Expect(podOf(g, name, ".status.containerStatuses[0].ready")).To(Equal("true"))
		}, 15*time.Minute, 15*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			logs, err := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "-l", "app="+name+"-standalone", "--tail=-1"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(logs).To(ContainSubstring("NVIDIA L4"), "Ollama reports the GPU it runs on")
		}, 2*time.Minute, 10*time.Second).Should(Succeed())
		script := fmt.Sprintf(`curl -sS -m 120 -X POST http://%s-standalone.%s.svc.cluster.local:11434/v1/chat/completions -H "Content-Type: application/json" `+
			`-d '{"model":"qwen-0.5b","messages":[{"role":"user","content":"Say hello in three words."}],"max_tokens":20}'`, name, ns)
		Eventually(func(g Gomega) {
			_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "pod", "curl-"+name, "--ignore-not-found", "--wait"))
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "run", "curl-"+name, "--image=curlimages/curl:8.11.1", "--restart=Never",
				"--attach", "--rm", "--quiet", "--command", "--", "sh", "-c", script))
			g.Expect(err).NotTo(HaveOccurred(), out)
			g.Expect(out).To(ContainSubstring(`"role":"assistant"`))
		}, 5*time.Minute, 15*time.Second).Should(Succeed())
	}

	BeforeAll(func() {
		out, err := utils.Run(exec.Command("kubectl", "get", "nodes", "-l", "cloud.google.com/gke-accelerator=nvidia-l4", "-o", "name"))
		if err != nil || strings.TrimSpace(out) == "" {
			Skip("no NVIDIA L4 node: M56 runs on the GKE GPU lane")
		}
		_, _ = utils.Run(exec.Command("kubectl", "create", "ns", ns))
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: gpu-artifact, namespace: %s}
spec:
  source: {type: ollama, ref: "qwen2.5:0.5b"}
  format: gguf
`, ns))
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelartifact", "gpu-artifact", "-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Ready"))
		}, 10*time.Minute, 5*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			for _, kind := range []string{"modelpools", "pods", "resourceclaims", "events"} {
				out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", kind, "-o", "yaml"))
				_, _ = fmt.Fprintf(GinkgoWriter, "%s:\n%s\n", kind, out)
			}
		}
	})

	It("[gpu] serves on the GPU model the pool names, and leaves a pool naming another model Pending", func() {
		pool("on-l4", "gpu-l4", fractional)
		serves("on-l4")
		Eventually(func(g Gomega) {
			node := podOf(g, "on-l4", ".spec.nodeName")
			label, err := utils.Run(exec.Command("kubectl", "get", "node", node, "-o", `jsonpath={.metadata.labels.cloud\.google\.com/gke-accelerator}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(label).To(Equal("nvidia-l4"))
		}, time.Minute, 5*time.Second).Should(Succeed())
		if mode == "dra" {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "resourceclaims", "-o",
				`jsonpath={range .items[*]}{.status.allocation.devices.results[0].driver}{"\n"}{end}`))
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("gpu.nvidia.com"), "the pool's GPU came from the DRA driver")
		}

		pool("on-h100", "gpu-h100", fractional)
		Eventually(func(g Gomega) {
			g.Expect(podOf(g, "on-h100", ".status.phase")).To(Equal("Pending"))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(podOf(g, "on-h100", ".status.phase")).To(Equal("Pending"))
		}, 90*time.Second, 15*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			events, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "events", "--field-selector", "reason=FailedScheduling", "-o", "jsonpath={.items[*].message}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(events).To(Or(ContainSubstring("affinity"), ContainSubstring("claim")), "no node has an H100")
		}, time.Minute, 10*time.Second).Should(Succeed())
		_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "modelpool", "on-h100", "--wait=false"))
	})

	It("[gpu] runs two pools on one shared GPU", func() {
		if fractional == "none" {
			Skip("the lane's GPU is not shared (E2E_GPU_MODE " + mode + ")")
		}
		pool("shared-b", "gpu-l4", fractional)
		serves("shared-b")
		serves("on-l4")
		if mode == "mps" {
			Expect(utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "app=shared-b-standalone", "-o", "jsonpath={.items[0].spec.hostIPC}"))).To(Equal("true"))
		}
	})
})
