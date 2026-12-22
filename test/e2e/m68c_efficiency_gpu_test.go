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
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/test/utils"
)

// M68c: the GPU findings, on a GPU that is not there. A worker advertises one, a pod of the spec's
// serves the series NVIDIA's dcgm-exporter would, and a RayService pool on real Ray holds the GPU with
// a stand-in for the model (testdata/ray-llm-standin). While the pool is busy with a fifth of the
// card's memory, half a card would do. Once its GPU is idle, the report's own patch takes it to zero,
// and the card is then the cluster's idle capacity. What only a real GPU node shows is not proven
// here: docs/guides/efficiency.md, Coverage. Nightly, and only on a lane with OpenCost.
var _ = Describe("M68c: Efficiency recommendations for a GPU pool [nightly] (a card too large, then an idle pool taken to zero by its report's patch, on a simulated GPU)", Ordered, func() {
	const (
		ns            = "e2e-m68c"
		pool          = "ray"
		report        = "modelpool-" + pool
		telemetry     = "gpu-telemetry"
		clusterReport = "platforminventory-cluster"
		sharingLabel  = "nvidia.com/gpu.sharing-strategy"
		idleWindow    = 5 * time.Minute
		sizingWindow  = 10 * time.Minute
		// The lane's prices make the GPU 730 a month, and the pool's CPU and memory about 210.
		gpuMonthly = 500.0
	)
	kubectl := func(args ...string) string {
		GinkgoHelper()
		out, err := utils.Run(exec.Command("kubectl", args...))
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	workers := func() []string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "ray.io/node-type=worker",
			"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}"))
		return strings.Fields(out)
	}
	// showGPU sets what the exporter says about the pool's GPU: how busy it is, in percent, and with a
	// fifth of its memory in use.
	showGPU := func(busy int) {
		GinkgoHelper()
		pods := workers()
		Expect(pods).To(HaveLen(1))
		labels := fmt.Sprintf(`{gpu="0",modelName="NVIDIA L4",namespace=%q,pod=%q,container="ray-worker"}`, ns, pods[0])
		cmd := exec.Command("kubectl", "-n", ns, "exec", "-i", telemetry, "--", "sh", "-c", "cat > /www/new && mv /www/new /www/metrics.txt")
		cmd.Stdin = strings.NewReader(fmt.Sprintf("DCGM_FI_DEV_GPU_UTIL_RATIO%[1]s %[2]g\n"+
			"DCGM_FI_DEV_FB_USED_BYTES%[1]s 4600e6\nDCGM_FI_DEV_FB_FREE_BYTES%[1]s 18400e6\n", labels, float64(busy)/100))
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
	}
	// ask sends the pool one request, on the head, where Ray Serve listens too.
	ask := func(g Gomega) {
		head, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "ray.io/node-type=head", "-o", "name"))
		g.Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "exec", strings.TrimSpace(head), "-c", "ray-head", "--",
			"python", "-c", "import urllib.request as u; u.urlopen('http://localhost:8000/', timeout=20).read()"))
		g.Expect(err).NotTo(HaveOccurred())
	}
	inventory := func() string {
		out, _ := utils.Run(exec.Command("kubectl", "get", "platforminventory", "cluster", "-o",
			`jsonpath={range .status.accelerators[*]}{.class} {.mechanism} {.sharing} {.allocatable} {.requested}|{end}`))
		return out
	}

	var worker string

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "get", "ns", "opencost")); err != nil {
			Skip("the lane has no OpenCost: bootstrap it with WITH_OPENCOST=1")
		}
		By("a stand-in for the Ray LLM image, which needs an NVIDIA GPU")
		root, err := utils.GetProjectDir()
		Expect(err).NotTo(HaveOccurred())
		const image = "ghcr.io/intutic/ray-llm-standin:dev"
		_, err = utils.Run(exec.Command("docker", "build", "-q", "-t", image, filepath.Join(root, "test/e2e/testdata/ray-llm-standin")))
		Expect(err).NotTo(HaveOccurred())
		Expect(utils.LoadImageToKindClusterWithName(image)).To(Succeed())

		worker = simulateGPUM66(map[string]string{"nvidia.com/gpu.product": "NVIDIA-L4"})
		_, _ = utils.Run(exec.Command("kubectl", "label", "node", worker, sharingLabel+"-"))
		enableEfficiencyM68(idleWindow, sizingWindow, "RAY_SERVE_IMAGE="+image)

		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		kubectl("create", "ns", ns)
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--timeout=240s"))
		})
		onboardNamespaceForKagent(ns, "")
		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: tiny, namespace: %[1]s}
spec:
  source: {type: huggingface, ref: "hf-internal-testing/tiny-random-gpt2"}
  format: safetensors
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: %[2]s, namespace: %[1]s}
spec:
  baseModel: tiny-gpt2
  artifactRef: tiny
  autoscaling: {minReplicas: 1, maxReplicas: 1, targetQueueDepth: 4}
  serving: {mode: RayService}
  hardware: {accelerator: gpu-l4, count: 1}
---
# A real exporter runs in a namespace of its own. This one is under the tenant's default deny.
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: %[3]s, namespace: %[1]s}
spec:
  podSelector: {matchLabels: {app: %[3]s}}
  policyTypes: [Ingress]
  ingress:
  - from: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: monitoring}}}]
    ports: [{port: 9400}]
---
apiVersion: v1
kind: Pod
metadata:
  name: %[3]s
  namespace: %[1]s
  labels: {app: %[3]s}
  annotations: {prometheus.io/scrape: "true", prometheus.io/port: "9400", prometheus.io/path: /metrics.txt}
spec:
  restartPolicy: Never
  containers:
  - name: httpd
    image: busybox:1.37
    command: [sh, -c, "mkdir -p /www && exec httpd -f -p 9400 -h /www"]
`, ns, pool, telemetry))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpool", pool, "-o", `jsonpath={.status.conditions[?(@.type=="Serving")]}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring(`"status":"True"`), out)
			g.Expect(workers()).To(HaveLen(1))
		}, 12*time.Minute, 10*time.Second).Should(Succeed())
		kubectl("-n", ns, "wait", "--for=condition=Ready", "pod/"+telemetry, "--timeout=60s")
		showGPU(40)
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			for _, args := range [][]string{
				{"-n", ns, "get", "modelpools,efficiencyreports,rayservices,rayclusters,pods,networkpolicies", "-o", "yaml"},
				{"-n", "agentidp-system", "get", "efficiencyreport", clusterReport, "-o", "yaml"},
				{"get", "platforminventory", "cluster", "-o", "yaml"},
				{"-n", "agentidp-system", "logs", "deployment/agentidp-controller-manager", "-c", "manager", "--tail=40"},
				{"-n", "kuberay-system", "logs", "deployment/kuberay-operator", "--tail=40"},
			} {
				out, _ := utils.Run(exec.Command("kubectl", args...))
				_, _ = fmt.Fprintf(GinkgoWriter, "%s:\n%s\n", strings.Join(args, " "), out)
			}
		}
	})

	It("lists the card and who holds it in the inventory", func() {
		Eventually(inventory, 6*time.Minute, 10*time.Second).Should(ContainSubstring("gpu-l4 DevicePlugin none 1 1|"))
	})

	It("finds a pool idle that nobody has asked anything yet, from Ray's own metrics", func() {
		Eventually(func(g Gomega) {
			r := efficiencyReportM68(g, ns, report)
			found := findingM68(r, platformv1beta1.FindingIdlePool)
			g.Expect(found).NotTo(BeNil(), evaluatedM68(r))
			g.Expect(found.Evidence).To(ContainElement(platformv1beta1.EfficiencyEvidence{Name: "requests", Value: "0"}))
		}, idleWindow+4*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("finds a busy pool's card twice the size it needs, and offers half of it only where cards are shared", func() {
		var found *platformv1beta1.EfficiencyFinding
		Eventually(func(g Gomega) {
			ask(g)
			r := efficiencyReportM68(g, ns, report)
			g.Expect(findingM68(r, platformv1beta1.FindingIdlePool)).To(BeNil(), "it is asked something every few seconds")
			found = findingM68(r, platformv1beta1.FindingOversizedAccelerator)
			g.Expect(found).NotTo(BeNil(), evaluatedM68(r))
		}, sizingWindow+5*time.Minute, 5*time.Second).Should(Succeed())
		Expect(found.Evidence).To(ContainElement(platformv1beta1.EfficiencyEvidence{Name: "gpuMemPeak", Value: "20%"}))
		Expect(found.Patch).To(BeEmpty(), "no card here is shared")

		By("the node shares its card by time-slicing")
		kubectl("label", "node", worker, sharingLabel+"=time-slicing")
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "label", "node", worker, sharingLabel+"-"))
		})
		Eventually(func(g Gomega) {
			ask(g)
			r := efficiencyReportM68(g, ns, report)
			found = findingM68(r, platformv1beta1.FindingOversizedAccelerator)
			g.Expect(found).NotTo(BeNil(), evaluatedM68(r))
			g.Expect(found.Patch).To(MatchJSON(`{"spec":{"hardware":{"fractional":"timeslice","gpuFraction":"0.5"}}}`))
			g.Expect(found.MonthlySavings).NotTo(BeNil())
			g.Expect(found.MonthlySavings.AsApproximateFloat64()).To(BeNumerically("~", 365, 100), "half of the card")
		}, 7*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("finds the pool idle once nobody asks it anything, and goes to zero with the report's patch", func() {
		showGPU(0)
		var r platformv1beta1.EfficiencyReport
		var found *platformv1beta1.EfficiencyFinding
		Eventually(func(g Gomega) {
			r = efficiencyReportM68(g, ns, report)
			found = findingM68(r, platformv1beta1.FindingIdlePool)
			g.Expect(found).NotTo(BeNil(), evaluatedM68(r))
		}, idleWindow+4*time.Minute, 5*time.Second).Should(Succeed())
		Expect(found.Evidence).To(ContainElement(platformv1beta1.EfficiencyEvidence{Name: "requests", Value: "0"}),
			"Ray's own metrics, read on the pool's pods")
		Expect(found.Patch).To(MatchJSON(`{"spec":{"scaleToZero":true,"autoscaling":{"minReplicas":0}}}`))
		Expect(found.MonthlySavings).NotTo(BeNil())
		Expect(found.MonthlySavings.AsApproximateFloat64()).To(BeNumerically(">", gpuMonthly))
		Expect(r.Status.CostSource).To(Equal(platformv1beta1.EfficiencyCostSource("OpenCost")))
		Expect(r.Status.MonthlyCost).NotTo(BeNil())
		Expect(r.Status.MonthlyCost.AsApproximateFloat64()).To(BeNumerically(">", found.MonthlySavings.AsApproximateFloat64()),
			"the head stays, and is not part of the saving")

		By("the patch frees the GPU")
		kubectl("-n", ns, "patch", "modelpool", pool, "--type", "merge", "-p", found.Patch)
		Eventually(workers, 6*time.Minute, 5*time.Second).Should(BeEmpty())
		Eventually(func(g Gomega) {
			g.Expect(findingM68(efficiencyReportM68(g, ns, report), platformv1beta1.FindingIdlePool)).To(BeNil())
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("counts the freed card as the cluster's idle capacity", func() {
		Eventually(inventory, 6*time.Minute, 10*time.Second).Should(ContainSubstring("gpu-l4 DevicePlugin none 1 0|"))
		Eventually(func(g Gomega) {
			r := efficiencyReportM68(g, "agentidp-system", clusterReport)
			found := findingM68(r, platformv1beta1.FindingIdleAcceleratorCapacity)
			g.Expect(found).NotTo(BeNil(), evaluatedM68(r))
			g.Expect(found.Evidence).To(ContainElements(
				platformv1beta1.EfficiencyEvidence{Name: "class", Value: "gpu-l4"},
				platformv1beta1.EfficiencyEvidence{Name: "requested", Value: "0"}))
		}, idleWindow+6*time.Minute, 5*time.Second).Should(Succeed())
	})
})
