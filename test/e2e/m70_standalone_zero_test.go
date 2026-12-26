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

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/test/utils"
)

// M70: a Standalone pool scales to zero behind the KEDA HTTP add-on, with real vLLM on CPU. The pool
// keeps a replica until its report calls it idle; its owner asked for that to be applied, so the
// operator lets it go to zero. A request through LiteLLM is then held while the pool starts, and
// answered. Nothing but LiteLLM reaches the add-on's interceptor. Nightly, like M37b.
var _ = Describe("M70: a Standalone pool scales to zero [nightly] (idle, let go by its own report, and woken by the next request through the router)", Ordered, func() {
	const (
		ns         = "e2e-m70"
		pool       = "qwen"
		deployment = pool + "-standalone"
		model      = "pool-" + ns + "-" + pool
		idleWindow = 3 * time.Minute
	)
	field := func(kind, name, jsonpath string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", kind, name, "--ignore-not-found", "-o", "jsonpath="+jsonpath))
		return strings.TrimSpace(out)
	}
	condition := func(name string) string {
		return field("modelpool", pool, fmt.Sprintf(`{range .status.conditions[?(@.type==%q)]}{.status}/{.reason}{end}`, name))
	}
	// ask sends a request to LiteLLM from its own pod, which has the key.
	ask := func() (string, error) {
		return utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deploy/litellm", "-c", "litellm", "--", "python3", "-c", `
import json, os, sys, urllib.request
body = {"model": sys.argv[1], "messages": [{"role": "user", "content": "Say yes."}], "max_tokens": 4}
req = urllib.request.Request("http://127.0.0.1:4000/v1/chat/completions", json.dumps(body).encode(),
    {"Content-Type": "application/json", "Authorization": "Bearer " + os.environ["LITELLM_MASTER_KEY"]})
print(urllib.request.urlopen(req, timeout=900).read().decode())`, model))
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "-n", "keda", "get", "deploy/keda-add-ons-http-interceptor")); err != nil {
			Skip("the KEDA HTTP add-on is not installed (hack/kind/bootstrap.sh step 7c)")
		}
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=true", "--timeout=300s"))
		})
		onboardNamespaceForKagent(ns, "")

		By("what the chart renders with operator.env.kedaHTTPNamespace")
		policies, err := utils.Run(exec.Command("helm", "template", "agentidp", "charts/agent-idp", "-n", "agentidp-system",
			"--set", "networkPolicy.enabled=true", "--set", "operator.env.kedaHTTPNamespace=keda",
			"--show-only", "templates/networkpolicy/keda-http.yaml"))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM19(policies)
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "delete", "networkpolicy", "agentidp-allow-litellm-to-interceptor", "--ignore-not-found"))
			_, _ = utils.Run(exec.Command("kubectl", "-n", "keda", "delete", "networkpolicy", "agentidp-keda-interceptor", "--ignore-not-found"))
		})
		enableEfficiencyM68(idleWindow, 6*time.Minute, "EFFICIENCY_APPLY=true", "KEDA_HTTP_NAMESPACE=keda")

		applyManifestM19(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: qwen-artifact, namespace: %[1]s}
spec:
  source: {type: huggingface, ref: "Qwen/Qwen2.5-0.5B-Instruct"}
  format: safetensors
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: %[2]s, namespace: %[1]s, annotations: {%[4]s: %[5]s}}
spec:
  baseModel: qwen-0.5b
  artifactRef: qwen-artifact
  autoscaling: {minReplicas: 1, maxReplicas: 1, targetQueueDepth: 4}
  serving: {mode: Standalone, engine: vllm}
  storage: {cache: {size: 5Gi}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: asker, namespace: %[1]s}
spec:
  harness: {type: Custom, image: "ghcr.io/intutic/harness-echo:dev", systemMessage: "You answer."}
  model: {backend: VLLM, modelPoolRef: %[2]s, hardware: {accelerator: none}}
  guardrails: {dlp: none}
---
apiVersion: v1
kind: Pod
metadata: {name: %[3]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"]}
`, ns, pool, curlPodNameM15, platformv1beta1.AnnotationEfficiency, platformv1beta1.EfficiencyApply))
		Eventually(func(g Gomega) {
			g.Expect(condition("Serving")).To(Equal("True/DeploymentReady"))
		}, 30*time.Minute, 15*time.Second).Should(Succeed())
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			for _, kind := range []string{"modelpools", "managedagents", "efficiencyreports", "interceptorroutes", "scaledobjects", "hpa", "deployments", "pods", "networkpolicies"} {
				out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", kind, "-o", "yaml"))
				_, _ = fmt.Fprintf(GinkgoWriter, "%s:\n%s\n", kind, out)
			}
			for _, d := range []string{"keda-add-ons-http-interceptor", "keda-add-ons-http-external-scaler", "keda-operator"} {
				out, _ := utils.Run(exec.Command("kubectl", "-n", "keda", "logs", "deploy/"+d, "--tail=40"))
				_, _ = fmt.Fprintf(GinkgoWriter, "%s:\n%s\n", d, out)
			}
		}
	})

	It("goes to zero once its report finds it idle, and its agent stays Ready", func() {
		Expect(field("scaledobject", deployment, "{.metadata.name}")).To(BeEmpty(), "with a floor of one the pool is left alone")
		By("the report's patch is applied, and the router calls the pool through the interceptor")
		Eventually(func(g Gomega) {
			g.Expect(field("modelpool", pool, "{.spec.autoscaling.minReplicas}")).To(BeElementOf("", "0"))
			g.Expect(field("modelpool", pool, `{.metadata.annotations.platform\.agentidp\.io/efficiency-applied}`)).To(ContainSubstring("IdlePool"))
			g.Expect(condition("ScaleToZeroRouted")).To(Equal("True/Routed"))
		}, idleWindow+8*time.Minute, 10*time.Second).Should(Succeed())
		By("KEDA stops it after its five idle minutes")
		Eventually(func(g Gomega) {
			g.Expect(field("deployment", deployment, "{.spec.replicas}")).To(Equal("0"))
			g.Expect(condition("Serving")).To(Equal("True/ScaledToZero"))
		}, 12*time.Minute, 10*time.Second).Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(field("deployment", deployment, "{.spec.replicas}")).To(Equal("0"), "nothing but a request wakes it")
			g.Expect(field("managedagent", "asker", `{.status.conditions[?(@.type=="Ready")].status}`)).To(Equal("True"))
		}, 2*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("lets nobody but the router use the interceptor", func() {
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "10",
			"-H", "X-Agentidp-Pool: "+ns+"."+pool, "http://keda-add-ons-http-interceptor-proxy.keda.svc.cluster.local:8080/v1/models"))
		Expect(err).To(HaveOccurred(), out)
		Expect(field("deployment", deployment, "{.spec.replicas}")).To(Equal("0"))
	})

	It("starts again for a request through the router, and answers it", func() {
		start := time.Now()
		out, err := ask()
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring(`"finish_reason"`))
		_, _ = fmt.Fprintf(GinkgoWriter, "answered %s after the pool was at zero\n", time.Since(start).Round(time.Second))
		Expect(field("deployment", deployment, "{.status.readyReplicas}")).To(Equal("1"))
		Eventually(func(g Gomega) {
			g.Expect(condition("Serving")).To(Equal("True/DeploymentReady"))
		}, time.Minute, 5*time.Second).Should(Succeed())
	})
})
