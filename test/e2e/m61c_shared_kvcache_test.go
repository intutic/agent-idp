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

// M61c (provider hub, part 3): a KV cache shared across replicas and machines, on a ReadWriteMany
// volume (kvCache.shared, AIBrix's SHFS backend over NFS). Two replicas run at once and each reads
// the blocks the other wrote; then the machine under them is replaced and the engines on the new
// one read the blocks the old one wrote.
//
// GPU only, like M61b, with E2E_KVCACHE_ENGINE_IMAGE and a ReadWriteMany class in
// E2E_KVCACHE_RWX_CLASS (the GKE lane's standard-rwx, WITH_FILESTORE=1). The two replicas need two
// GPUs, or one GPU shared: E2E_KVCACHE_FRACTIONAL=timeslice (GPU_MODE=timeslice) gives each 0.45 of
// one. The second case runs E2E_KVCACHE_REPLACE_NODE with the replicas' node as its argument
// (hack/serving/replace-gpu-node.sh), and is skipped without it.
var _ = Describe("M61c: [nightly] a KV cache shared across replicas and machines", Ordered, func() {
	const (
		ns    = "e2e-m61c"
		class = "e2e-m61c-shared"
		pool  = "shared-pool"
		curl  = "e2e-m61c-curl"
	)
	accelerator := os.Getenv("E2E_SERVING_ACCELERATOR")
	engineImage := os.Getenv("E2E_KVCACHE_ENGINE_IMAGE")
	rwxClass := os.Getenv("E2E_KVCACHE_RWX_CLASS")
	fractional := cmp.Or(os.Getenv("E2E_KVCACHE_FRACTIONAL"), "none")
	replaceNode := os.Getenv("E2E_KVCACHE_REPLACE_NODE")
	get := func(kind, name, path string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", kind, name, "--ignore-not-found", "-o", "jsonpath="+path))
		return strings.TrimSpace(out)
	}
	// engines are the pool's Running, ready engine pods, by name.
	engines := func() []string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "app="+pool+"-standalone",
			"--field-selector", "status.phase=Running",
			"-o", `jsonpath={range .items[?(@.status.containerStatuses[0].ready==true)]}{.metadata.name}{"\n"}{end}`))
		return strings.Fields(out)
	}
	logs := func(pod string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", pod, "-c", "vllm", "--tail=-1"))
		return out
	}
	hasOps := func(pod, kind string) bool {
		return regexp.MustCompile(kind + `: Num\. of ops: [1-9][0-9]*, Total num\. of tokens: [1-9][0-9]*`).MatchString(logs(pod))
	}
	prompt := strings.Repeat("a shared cache outlives the engine that wrote it ", 110)
	// complete sends the long prompt to one engine pod, by its IP.
	complete := func(pod string) {
		ip := get("pod", pod, "{.status.podIP}")
		Expect(ip).NotTo(BeEmpty())
		body := fmt.Sprintf(`{"model":"qwen-0.5b","prompt":%q,"max_tokens":4}`, prompt)
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curl, "--", "curl", "-sS", "-m", "120",
			"http://"+ip+":8000/v1/completions", "-H", "Content-Type: application/json", "-d", body))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring(`"prompt_tokens"`), out)
	}
	// machine is the GCE instance behind a node, or its system UUID elsewhere.
	machine := func(node string) string {
		out, _ := utils.Run(exec.Command("kubectl", "get", "node", node, "-o",
			`jsonpath={.metadata.annotations.container\.googleapis\.com/instance_id}|{.status.nodeInfo.systemUUID}`))
		return strings.TrimSpace(out)
	}
	waitEngines := func(n int) []string {
		var pods []string
		Eventually(func(g Gomega) {
			pods = engines()
			g.Expect(pods).To(HaveLen(n))
		}, 30*time.Minute, 15*time.Second).Should(Succeed())
		return pods
	}

	BeforeAll(func() {
		if accelerator == "" || engineImage == "" || rwxClass == "" {
			Skip("a shared KV cache across replicas needs a GPU lane and a ReadWriteMany class: set E2E_SERVING_ACCELERATOR, " +
				"E2E_KVCACHE_ENGINE_IMAGE and E2E_KVCACHE_RWX_CLASS (hack/serving/bootstrap-serving-gke.sh with WITH_FILESTORE=1)")
		}
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		share := ""
		if fractional != "none" {
			share = `, gpuFraction: "0.45"`
		}
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ServingClass
metadata: {name: %[2]s}
spec:
  provider: aibrix
  aibrix:
    kvCache:
      engineImage: %[3]q
      hostMemoryGiB: 2
      shared: {size: 1Ti, storageClassName: %[4]s, accessMode: ReadWriteMany, ingestion: All}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: qwen-base, namespace: %[1]s}
spec: {source: {type: huggingface, ref: "Qwen/Qwen2.5-0.5B-Instruct"}, format: safetensors}
---
apiVersion: v1
kind: Pod
metadata: {name: %[5]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers: [{name: curl, image: "curlimages/curl:8.10.1", command: ["sh", "-c", "sleep 7200"]}]
`, ns, class, engineImage, rwxClass, curl))
		Eventually(func(g Gomega) {
			g.Expect(get("modelartifact", "qwen-base", "{.status.phase}")).To(Equal("Ready"))
		}, 15*time.Minute, 5*time.Second).Should(Succeed())
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: %[2]s, namespace: %[1]s}
spec:
  baseModel: qwen-0.5b
  artifactRef: qwen-base
  hardware: {accelerator: %[4]s, count: 1, fractional: %[5]s%[6]s}
  autoscaling: {minReplicas: 2, maxReplicas: 2, targetQueueDepth: 4}
  serving: {mode: Standalone, engine: vllm, className: %[3]s}
`, ns, pool, class, accelerator, fractional, share))
	})

	AfterAll(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpools,deployments,pods,pvc", "-o", "wide"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\n", out)
			for _, pod := range engines() {
				_, _ = fmt.Fprintf(GinkgoWriter, "%s:\n%s\n", pod, logs(pod))
			}
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "servingclass", class, "--ignore-not-found"))
	})

	It("runs two replicas on one ReadWriteMany volume, and each reads the blocks the other wrote", func() {
		pods := waitEngines(2)
		Expect(get("persistentvolumeclaim", pool+"-kvcache", "{.spec.accessModes[0]}")).To(Equal("ReadWriteMany"))
		writer, reader := pods[0], pods[1]
		Expect(hasOps(reader, "RECV")).To(BeFalse())

		By("one replica writing a long prompt's blocks to the volume")
		complete(writer)
		Eventually(func() bool { return hasOps(writer, "SEND") }, 2*time.Minute, 10*time.Second).Should(BeTrue())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", writer, "-c", "vllm", "--",
				"sh", "-c", "find /aibrix-kvcache -type f | wc -l"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).NotTo(Equal("0"))
		}, 2*time.Minute, 10*time.Second).Should(Succeed())

		By("the other replica, which never saw the prompt, receiving them from the volume")
		complete(reader)
		Eventually(func() bool { return hasOps(reader, "RECV") }, 2*time.Minute, 10*time.Second).Should(BeTrue(),
			"the second replica received blocks it never computed")
	})

	It("moves to another machine, whose engines read the blocks the first machine wrote", func() {
		if replaceNode == "" {
			Skip("set E2E_KVCACHE_REPLACE_NODE to a command that replaces a node (hack/serving/replace-gpu-node.sh)")
		}
		pods := engines()
		Expect(pods).NotTo(BeEmpty())
		node := get("pod", pods[0], "{.spec.nodeName}")
		before := machine(node)
		Expect(before).NotTo(BeEmpty())

		By("replacing the machine under the replicas: " + node)
		out, err := utils.Run(exec.Command("sh", "-c", replaceNode+" "+node))
		Expect(err).NotTo(HaveOccurred(), out)
		Eventually(func(g Gomega) {
			now := engines()
			g.Expect(now).To(HaveLen(2))
			for _, p := range now {
				g.Expect(p).NotTo(BeElementOf(pods), "a new engine pod")
				g.Expect(machine(get("pod", p, "{.spec.nodeName}"))).NotTo(Equal(before), "on another machine")
			}
		}, 40*time.Minute, 20*time.Second).Should(Succeed())

		By("an engine on the new machine receiving the blocks from the volume")
		reader := engines()[0]
		Expect(hasOps(reader, "RECV")).To(BeFalse())
		complete(reader)
		Eventually(func() bool { return hasOps(reader, "RECV") }, 2*time.Minute, 10*time.Second).Should(BeTrue(),
			"blocks the first machine wrote, read on the second")
	})
})
