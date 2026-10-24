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
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M37b: a Standalone ModelPool with autoscaling.metric QueueDepth scales on its engine's own queue.
// Real vLLM CPU replicas of Qwen2.5-0.5B: the operator renders a KEDA ScaledObject (no HPA of its
// own), Prometheus (bootstrap) scrapes vLLM's /metrics through the pool's NetworkPolicy, and KEDA
// scales on the requests waiting and running per replica. Six clients hold the queue above the
// target of two per replica, KEDA adds the second replica, which comes up and serves, and once the
// load stops the pool returns to its floor. Nightly, like M37. E2E_SERVING_ACCELERATOR (as in M8)
// runs it on a GPU lane (hack/serving/bootstrap-serving-gke.sh); a lane with one GPU cannot place
// the second replica, so there the spec checks that it waits for a GPU instead of serving.
var _ = Describe("M37b: ModelPool queue-depth autoscaling [nightly] (a QueueDepth pool's KEDA ScaledObject scales vLLM replicas on the engine's queue)", Ordered, func() {
	const (
		testNamespace = "e2e-m37b"
		artifactName  = "qwen-artifact"
		pool          = "qwen"
		deployment    = pool + "-standalone"
		loadStop      = "/tmp/m37b-stop"
		prometheus    = "http://prometheus-server.monitoring.svc.cluster.local"
	)

	field := func(kind, name, jsonpath string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kind, name, "-o", "jsonpath="+jsonpath))
		return strings.TrimSpace(out)
	}
	// queue is what Prometheus holds of the pool's queue, as the ScaledObject queries it.
	queue := func(g Gomega) string {
		query := fmt.Sprintf(`sum({__name__=~"vllm:num_requests_(waiting|running)",namespace="%s"})`, testNamespace)
		out, err := utils.Run(exec.Command("kubectl", "-n", "monitoring", "exec", "deploy/prometheus-server", "-c", "prometheus-server", "--",
			"wget", "-qO-", "http://localhost:9090/api/v1/query?query="+url.QueryEscape(query)))
		g.Expect(err).NotTo(HaveOccurred())
		return out
	}

	accelerator := os.Getenv("E2E_SERVING_ACCELERATOR")
	hardware := ""
	if accelerator != "" {
		hardware = fmt.Sprintf("\n  hardware: {accelerator: %s, count: 1}", accelerator)
	}
	// gpus is what the lane's nodes can give the pool's replicas.
	gpus := func() int {
		out, err := utils.Run(exec.Command("kubectl", "get", "nodes", "-o", `jsonpath={range .items[*]}{.status.allocatable.nvidia\.com/gpu}{"\n"}{end}`))
		Expect(err).NotTo(HaveOccurred())
		total := 0
		for line := range strings.FieldsSeq(out) {
			n, _ := strconv.Atoi(line)
			total += n
		}
		return total
	}

	BeforeAll(func() {
		By("KEDA and Prometheus are installed (hack/kind/bootstrap.sh step 7c)")
		for _, crd := range []string{"scaledobjects.keda.sh"} {
			if _, err := utils.Run(exec.Command("kubectl", "get", "crd", crd)); err != nil {
				Skip("KEDA is not installed: " + err.Error())
			}
		}
		_, err := utils.Run(exec.Command("kubectl", "-n", "monitoring", "rollout", "status", "deploy/prometheus-server", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())

		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+testNamespace, "--timeout=240s"))
		_, err = utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		// The GPU serving lane runs no kagent and enforces no NetworkPolicy (as M8 there), so its
		// namespaces have nothing to onboard into.
		if accelerator == "" {
			onboardNamespaceForKagent(testNamespace, "")
		}
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: %s, namespace: %s}
spec:
  source: {type: huggingface, ref: "Qwen/Qwen2.5-0.5B-Instruct"}
  format: safetensors
---
apiVersion: v1
kind: Pod
metadata: {name: %s, namespace: %s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"]}
`, artifactName, testNamespace, curlPodNameM15, testNamespace))
		Eventually(func(g Gomega) {
			g.Expect(field("modelartifact", artifactName, "{.status.phase}")).To(Equal("Ready"))
		}, 15*time.Minute, 10*time.Second).Should(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "touch", loadStop))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			for _, kind := range []string{"modelpools", "scaledobjects", "hpa", "deployments", "pods", "networkpolicies"} {
				out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", kind, "-o", "yaml"))
				_, _ = fmt.Fprintf(GinkgoWriter, "%s:\n%s\n", kind, out)
			}
			out, _ := utils.Run(exec.Command("kubectl", "-n", "keda", "logs", "deploy/keda-operator", "--tail=60"))
			_, _ = fmt.Fprintf(GinkgoWriter, "keda-operator:\n%s\n", out)
		}
	})

	It("adds a replica while the queue stays above target, and returns to the floor when the load stops", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: %s, namespace: %s}
spec:
  baseModel: qwen-0.5b
  artifactRef: %s
  autoscaling: {minReplicas: 1, maxReplicas: 2, targetQueueDepth: 2, metric: QueueDepth}
  serving: {mode: Standalone, engine: vllm}%s
`, pool, testNamespace, artifactName, hardware))
		Eventually(func(g Gomega) {
			g.Expect(field("modelpool", pool, `{.status.conditions[?(@.type=="Serving")].status}`)).To(Equal("True"))
		}, 20*time.Minute, 15*time.Second).Should(Succeed())
		Expect(field("scaledobject", deployment, "{.spec.scaleTargetRef.name}/{.spec.minReplicaCount}/{.spec.maxReplicaCount}/{.spec.triggers[0].metadata.serverAddress}")).
			To(Equal(deployment + "/1/2/" + prometheus))
		ownHPA, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "hpa", deployment, "--ignore-not-found", "-o", "name"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(ownHPA)).To(BeEmpty(), "the pool renders no HPA of its own; KEDA's is keda-hpa-"+deployment)

		By("Prometheus scrapes the replica's queue through the pool's NetworkPolicy, and KEDA is ready to scale")
		Eventually(func(g Gomega) {
			g.Expect(queue(g)).To(ContainSubstring(`"result":[{`))
			g.Expect(field("scaledobject", deployment, `{.status.conditions[?(@.type=="Ready")].status}`)).To(Equal("True"))
			g.Expect(field("deployment", deployment, "{.spec.replicas}")).To(Equal("1"))
		}, 6*time.Minute, 15*time.Second).Should(Succeed())

		By("six clients hold more than two requests per replica in vLLM's queue")
		endpoint := fmt.Sprintf("http://%s.%s.svc.cluster.local:8000/v1/chat/completions", deployment, testNamespace)
		body := `{"model":"qwen-0.5b","messages":[{"role":"user","content":"Write a long story about a lighthouse keeper."}],"max_tokens":256}`
		load := fmt.Sprintf(`rm -f %[1]s; for i in 1 2 3 4 5 6; do (while [ ! -f %[1]s ]; do curl -s -m 300 -o /dev/null -X POST %[2]s -H 'Content-Type: application/json' -d '%[3]s'; done) & done; wait`,
			loadStop, endpoint, body)
		cmd := exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "sh", "-c", load)
		Expect(cmd.Start()).To(Succeed())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "touch", loadStop))
			_ = cmd.Wait()
		})

		Eventually(func(g Gomega) {
			g.Expect(field("deployment", deployment, "{.spec.replicas}")).To(Equal("2"))
		}, 10*time.Minute, 15*time.Second).Should(Succeed())
		if accelerator != "" && gpus() < 2 {
			By("one GPU on the lane: the second replica waits for a GPU, and the first keeps serving")
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "events",
					"--field-selector", "reason=FailedScheduling", "-o", "jsonpath={.items[*].message}"))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(ContainSubstring("nvidia.com/gpu"))
				g.Expect(field("deployment", deployment, "{.status.readyReplicas}")).To(Equal("1"))
			}, 5*time.Minute, 15*time.Second).Should(Succeed())
		} else {
			By("the second replica comes up and serves")
			Eventually(func(g Gomega) {
				g.Expect(field("deployment", deployment, "{.status.readyReplicas}")).To(Equal("2"))
			}, 20*time.Minute, 15*time.Second).Should(Succeed())
		}

		By("a reconcile of the pool leaves KEDA's replica count alone")
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "annotate", "modelpool", pool, "e2e.agentidp.io/poke="+fmt.Sprint(time.Now().Unix()), "--overwrite"))
		Expect(err).NotTo(HaveOccurred())
		Consistently(func(g Gomega) {
			g.Expect(field("deployment", deployment, "{.spec.replicas}")).To(Equal("2"))
		}, 45*time.Second, 5*time.Second).Should(Succeed())

		By("with the load stopped, the pool returns to its floor after the HPA's stabilization window")
		_, err = utils.Run(exec.Command("kubectl", "-n", testNamespace, "exec", curlPodNameM15, "--", "touch", loadStop))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(field("deployment", deployment, "{.spec.replicas}")).To(Equal("1"))
		}, 15*time.Minute, 20*time.Second).Should(Succeed())
	})
})
