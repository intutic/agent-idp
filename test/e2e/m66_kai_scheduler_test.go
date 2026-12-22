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
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// kuberayBatchScheduler is the batch scheduler KubeRay runs (its --batch-scheduler flag): one per
// install, Volcano by default, KAI with WITH_KAI=1.
func kuberayBatchScheduler() string {
	out, err := utils.Run(exec.Command("kubectl", "-n", "kuberay-system", "get", "deployment", "kuberay-operator",
		"-o", "jsonpath={.spec.template.spec.containers[0].args}"))
	if err != nil {
		return ""
	}
	var args []string
	_ = json.Unmarshal([]byte(out), &args)
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--batch-scheduler="); ok {
			return v
		}
	}
	return ""
}

// simulateGPUM66 makes the first worker advertise one GPU, with labels, for the caller's specs, and
// answers the worker's name. A worker that has GPUs of its own stays as it is.
func simulateGPUM66(labels map[string]string) string {
	GinkgoHelper()
	worker, err := utils.Run(exec.Command("kubectl", "get", "nodes", "-l", "!node-role.kubernetes.io/control-plane",
		"-o", "jsonpath={.items[0].metadata.name}"))
	Expect(err).NotTo(HaveOccurred())
	worker = strings.TrimSpace(worker)
	// The node is marked when the GPU is this spec's, so one a killed run left behind is removed
	// here, never taken for a real GPU. The mark names the labels that go with it.
	const fakeGPU = "e2e.agentidp.io/fake-gpu"
	removeFakeGPU := func() {
		mark, _ := utils.Run(exec.Command("kubectl", "get", "node", worker, "-o", "jsonpath={.metadata.annotations.e2e\\.agentidp\\.io/fake-gpu}"))
		if mark = strings.TrimSpace(mark); mark == "" {
			return
		}
		for _, f := range []string{"capacity", "allocatable"} {
			_, _ = utils.Run(exec.Command("kubectl", "patch", "node", worker, "--subresource=status", "--type=json",
				"-p", fmt.Sprintf(`[{"op":"remove","path":"/status/%s/nvidia.com~1gpu"}]`, f)))
		}
		for label := range strings.FieldsFuncSeq(strings.TrimPrefix(mark, "true"), func(r rune) bool { return r == ',' }) {
			_, _ = utils.Run(exec.Command("kubectl", "label", "node", worker, label+"-"))
		}
		_, _ = utils.Run(exec.Command("kubectl", "annotate", "node", worker, fakeGPU+"-"))
	}
	removeFakeGPU()
	gpus, err := utils.Run(exec.Command("kubectl", "get", "node", worker, "-o", `jsonpath={.status.capacity.nvidia\.com/gpu}`))
	Expect(err).NotTo(HaveOccurred())
	if strings.TrimSpace(gpus) != "" {
		return worker
	}
	// Marked before the GPU appears, so a run killed in between leaves nothing unmarked.
	mark := "true"
	for label := range labels {
		mark += "," + label
	}
	_, err = utils.Run(exec.Command("kubectl", "annotate", "node", worker, fakeGPU+"="+mark, "--overwrite"))
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(removeFakeGPU)
	for label, value := range labels {
		_, err = utils.Run(exec.Command("kubectl", "label", "node", worker, label+"="+value, "--overwrite"))
		Expect(err).NotTo(HaveOccurred())
	}
	_, err = utils.Run(exec.Command("kubectl", "patch", "node", worker, "--subresource=status", "--type=json",
		"-p", `[{"op":"add","path":"/status/capacity/nvidia.com~1gpu","value":"1"}]`))
	Expect(err).NotTo(HaveOccurred())
	return worker
}

// M66: serving pods on KAI Scheduler (bootstrap WITH_KAI=1, or hack/kind/install-kai.sh and the
// chart's kai.enabled). A tenant gets a KAI Queue with its GPUs held to maxGPUs; a Ray pool in its
// namespace gang-schedules through KAI (KubeRay copies the queue label, KAI makes the cluster one
// PodGroup and places its pods); and a Standalone pool asking for a GPU the tenant's queue does not
// have stays Pending, its Serving condition carrying KAI's reason. Skipped unless KubeRay runs KAI.
var _ = Describe("M66: KAI Scheduler (serving pods gang-schedule in their tenant's KAI queue)", Ordered, func() {
	const (
		ns     = "e2e-m66"
		tenant = "e2e-m66-tenant"
		queue  = "tenant-" + tenant
	)
	apply := func(manifest string) {
		GinkgoHelper()
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		out, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), out)
	}

	BeforeAll(func() {
		if s := kuberayBatchScheduler(); s != "kai-scheduler" {
			Skip(fmt.Sprintf("KubeRay runs batch scheduler %q, not kai-scheduler (bootstrap WITH_KAI=1)", s))
		}
		env, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "get", "deployment", "agentidp-controller-manager",
			"-o", `jsonpath={.spec.template.spec.containers[?(@.name=="manager")].env[?(@.name=="SERVING_SCHEDULER")].value}`))
		Expect(err).NotTo(HaveOccurred())
		if strings.TrimSpace(env) != "kai" {
			Skip("the operator does not put serving pods on KAI (the chart's kai.enabled)")
		}
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err = utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		apply(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata: {name: %[2]s}
spec:
  quotas: {maxGPUs: 0}
---
apiVersion: platform.agentidp.io/v1beta1
kind: Workspace
metadata: {name: %[1]s, namespace: %[1]s}
spec: {tenantRef: %[2]s}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: base, namespace: %[1]s}
spec:
  source: {type: huggingface, ref: hf-internal-testing/tiny-random-gpt2}
  format: safetensors
`, ns, tenant))

		By("the tenant's KAI Queue, its GPUs held to maxGPUs (none)")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "tenant", tenant,
				"-o", `jsonpath={.status.conditions[?(@.type=="KAIQueueReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True"))
			out, err = utils.Run(exec.Command("kubectl", "get", "queues.scheduling.run.ai", queue,
				"-o", "jsonpath={.spec.parentQueue} {.spec.resources.gpu.limit}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("agentidp 0"))
		}, time.Minute, 2*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelartifact", "base", "-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("Ready"))
		}, 10*time.Minute, 5*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpools,rayservices,rayclusters,podgroups.scheduling.run.ai,pods", "-o", "wide"))
			pools, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpools", "-o",
				`jsonpath={range .items[*]}{.metadata.name}: {range .status.conditions[*]}{.type}={.status} {.reason} {.message}; {end}{"\n"}{end}`))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\npools:\n%s\n", out, pools)
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found", "--wait=false"))
	})

	It("gang-schedules a Ray pool's cluster through KAI in the tenant's queue", func() {
		apply(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: gang, namespace: %s}
spec:
  baseModel: tiny-gpt2
  artifactRef: base
  autoscaling: {minReplicas: 1, maxReplicas: 1, targetQueueDepth: 4}
  serving: {mode: RayService}
`, ns))
		By("the RayService carries the tenant's KAI queue, which KubeRay copies onto every Ray pod")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "rayservice", "gang",
				"-o", `jsonpath={.metadata.labels.kai\.scheduler/queue}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal(queue))
		}, time.Minute, 2*time.Second).Should(Succeed())

		By("KAI makes the Ray cluster one PodGroup, the head and the minimum workers together, and places its pods")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "podgroups.scheduling.run.ai",
				"-o", `jsonpath={range .items[*]}{.spec.queue} {.spec.minMember}{"\n"}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal(queue+" 2"), "head plus minReplicas (1) workers, as one gang")
			out, err = utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "ray.io/is-ray-node=yes",
				"-o", `jsonpath={range .items[*]}{.spec.schedulerName} {.metadata.labels.kai\.scheduler/queue} {.spec.nodeName}{"\n"}{end}`))
			g.Expect(err).NotTo(HaveOccurred())
			lines := strings.Split(strings.TrimSpace(out), "\n")
			g.Expect(lines).To(HaveLen(2), out)
			for _, l := range lines {
				f := strings.Fields(l)
				g.Expect(f).To(HaveLen(3), "every Ray pod placed by KAI: %s", out)
				g.Expect(f[:2]).To(Equal([]string{"kai-scheduler", queue}))
			}
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		// The gang is placed: the Ray cluster need not start (its head imports vLLM and Torch, minutes
		// of a kind node's CPU).
		_, _ = utils.Run(exec.Command("kubectl", "-n", ns, "delete", "modelpool", "gang", "--wait=false"))
	})

	It("keeps a pool asking for a GPU its tenant's queue does not have Pending, and its status says why", func() {
		// KAI looks for a node with GPUs before it reads a queue's limit, so on a cluster without one
		// it would answer "no node has GPU resources". A worker advertises one GPU for this spec (an
		// extended resource, set on the node's status as Kubernetes documents), which the spec removes.
		simulateGPUM66(nil)
		apply(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: gpu, namespace: %s}
spec:
  baseModel: tiny-gpt2
  artifactRef: base
  autoscaling: {minReplicas: 1, maxReplicas: 1, targetQueueDepth: 4}
  serving: {mode: Standalone}
  hardware: {accelerator: gpu-l4, count: 1}
`, ns))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpool", "gpu",
				"-o", `jsonpath={.status.conditions[?(@.type=="Serving")].reason}|{.status.conditions[?(@.type=="Serving")].message}`))
			g.Expect(err).NotTo(HaveOccurred())
			reason, msg, _ := strings.Cut(out, "|")
			g.Expect(reason).To(Equal("Unschedulable"), out)
			g.Expect(msg).To(And(ContainSubstring("OverLimit"), ContainSubstring(queue), ContainSubstring("GPU")),
				"KAI's own reason: the tenant's queue holds no GPU")
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "app=gpu-standalone",
			"-o", `jsonpath={range .items[*]}{.spec.schedulerName} {.spec.nodeName}|{end}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(HavePrefix("kai-scheduler |"), "on KAI, and placed nowhere")
	})
})
