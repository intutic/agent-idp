//go:build e2e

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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M61 [nightly]: a ModelPool on an aibrix ServingClass. Real vLLM on CPU serves Qwen2.5-0.5B with a
// LoRA adapter (onboarded from Hugging Face into the model store like any artifact); AIBrix's
// runtime sidecar downloads it from the store and loads it, the pool lists it in loadedAdapters,
// the router routes it as its own model to only the replicas that loaded it, an agent naming it in
// loraAdapters gets an answer from it through the gateway, removing it unloads it and its route,
// and with the class's autoscaler an AIBrix PodAutoscaler owns the pool's replicas. Skipped where
// AIBrix's API is not served (bootstrap WITH_AIBRIX=1, or hack/kind/install-aibrix.sh).
var _ = Describe("M61: [nightly] a ModelPool on an aibrix ServingClass", Ordered, func() {
	const (
		ns              = "e2e-m61"
		class           = "e2e-m61-aibrix"
		pool            = "lora-pool"
		agent           = "lora-agent"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)
	// get is the field, or "" when the object is not there (kubectl's NotFound text is not a value).
	get := func(kind, name, jsonpath string) string {
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", kind, name, "--ignore-not-found", "-o", "jsonpath="+jsonpath))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(out)
	}
	masterKey := func() string {
		out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "get", "secret", "litellm-master-key", "-o", "jsonpath={.data.key}"))
		Expect(err).NotTo(HaveOccurred())
		key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out))
		Expect(err).NotTo(HaveOccurred())
		return string(key)
	}
	routerChat := func(model string) (string, error) {
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"Write a Python one-liner that prints hello."}],"max_tokens":24}`, model)
		return utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "240",
			"http://litellm.agentidp-system.svc.cluster.local:4000/v1/chat/completions",
			"-H", "Authorization: Bearer "+masterKey(), "-H", "Content-Type: application/json", "-d", body))
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "get", "crd", "modeladapters.model.aibrix.ai")); err != nil {
			Skip("AIBrix is not installed (bootstrap WITH_AIBRIX=1, or hack/kind/install-aibrix.sh): " + err.Error())
		}
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ServingClass
metadata: {name: %[2]s}
spec: {provider: aibrix, aibrix: {adapters: true, autoscaler: None}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: qwen-base, namespace: %[1]s}
spec: {source: {type: huggingface, ref: "Qwen/Qwen2.5-0.5B-Instruct"}, format: safetensors}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: python-lora, namespace: %[1]s}
spec: {source: {type: huggingface, ref: "ali4566544/qwen2.5-0.5b-instruct-python-lora"}, format: lora}
---
apiVersion: v1
kind: Pod
metadata: {name: %[3]s, namespace: %[1]s}
spec:
  restartPolicy: Never
  containers: [{name: curl, image: "curlimages/curl:8.10.1", command: ["sh", "-c", "sleep 7200"]}]
`, ns, class, curlPodNameM15))
		for _, a := range []string{"qwen-base", "python-lora"} {
			Eventually(func(g Gomega) {
				g.Expect(get("modelartifact", a, "{.status.phase}")).To(Equal("Ready"))
			}, 10*time.Minute, 5*time.Second).Should(Succeed(), "onboarding "+a)
		}
		Eventually(func(g Gomega) {
			out, _ := utils.Run(exec.Command("kubectl", "get", "servingclass", class, "-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`))
			g.Expect(out).To(Equal("True"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelpools,modeladapters,podautoscalers,deployments,pods", "-o", "wide"))
			logs, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "deploy/"+pool+"-standalone", "-c", "aibrix-runtime", "--tail=40"))
			ctl, _ := utils.Run(exec.Command("kubectl", "-n", "aibrix-system", "logs", "deploy/aibrix-lora-controller-manager", "--tail=40"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nruntime:\n%s\nadapter controller:\n%s\n", out, logs, ctl)
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "servingclass", class, "--ignore-not-found"))
	})

	It("loads the adapter on the pool's replicas and routes it as its own model", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelPool
metadata: {name: %[2]s, namespace: %[1]s}
spec:
  baseModel: qwen-0.5b
  artifactRef: qwen-base
  adapters: [{name: python, artifactRef: python-lora}]
  autoscaling: {minReplicas: 1, maxReplicas: 2, targetQueueDepth: 4}
  serving: {mode: Standalone, engine: vllm, className: %[3]s}
`, ns, pool, class))
		Eventually(func(g Gomega) {
			g.Expect(get("modelpool", pool, `{.status.conditions[?(@.type=="Serving")].status}/{.status.loadedAdapters}`)).To(Equal(`True/["python"]`))
		}, 20*time.Minute, 15*time.Second).Should(Succeed(), "vLLM loads the base model, then AIBrix's runtime the adapter")
		model := "pool-" + ns + "-" + pool + "-lora-python"
		var out string
		Eventually(func(g Gomega) {
			var err error
			out, err = routerChat(model)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring(`"finish_reason"`), out)
		}, 5*time.Minute, 10*time.Second).Should(Succeed())
		// The router answers under the name asked for, so the evidence is its two hops: the route's
		// upstream is AIBrix's per-adapter Service, and vLLM there serves the adapter by name.
		info, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "30",
			"http://litellm.agentidp-system.svc.cluster.local:4000/model/info", "-H", "Authorization: Bearer "+masterKey()))
		Expect(err).NotTo(HaveOccurred())
		var models struct {
			Data []struct {
				ModelName     string `json:"model_name"`
				LiteLLMParams struct {
					APIBase string `json:"api_base"`
					Model   string `json:"model"`
				} `json:"litellm_params"`
			} `json:"data"`
		}
		Expect(json.Unmarshal([]byte(info), &models)).To(Succeed(), info)
		found := false
		for _, m := range models.Data {
			if m.ModelName == model {
				found = true
				Expect(m.LiteLLMParams.APIBase).To(Equal("http://" + pool + "-python." + ns + ".svc.cluster.local:8000/v1"))
				Expect(m.LiteLLMParams.Model).To(Equal("openai/" + pool + "-python"))
			}
		}
		Expect(found).To(BeTrue(), "the router has the adapter's route")
		direct, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "240",
			"http://"+pool+"-python."+ns+".svc.cluster.local:8000/v1/chat/completions", "-H", "Content-Type: application/json",
			"-d", `{"model":"`+pool+`-python","messages":[{"role":"user","content":"print hello"}],"max_tokens":16}`))
		Expect(err).NotTo(HaveOccurred())
		var resp struct{ Model string }
		Expect(json.Unmarshal([]byte(direct), &resp)).To(Succeed(), direct)
		Expect(resp.Model).To(Equal(pool+"-python"), "vLLM behind AIBrix's adapter Service serves the adapter by name")
		_ = out
	})

	It("answers an agent that names the adapter in loraAdapters, through the gateway", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: m61-guardrails, namespace: %[1]s}
spec: {dlp: {secrets: true, action: redact}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %[2]s, namespace: %[1]s}
spec:
  harness: {type: Custom, image: %[3]s, systemMessage: "Answer in one short sentence."}
  sandbox: {enabled: true}
  model: {backend: VLLM, modelPoolRef: %[4]s, loraAdapters: [{name: python}]}
  guardrails: {policyRef: m61-guardrails}
`, ns, agent, e2eImage("harness-chat"), pool))
		Eventually(func(g Gomega) {
			g.Expect(get("managedagent", agent, `{.status.conditions[?(@.type=="ModelReady")].reason}`)).To(Equal("ModelConfigAccepted"))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		endpoint := waitForGatewayEndpointM15(ns, agent, gatewayEndpoint)
		Eventually(func(g Gomega) {
			env, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pod", agent+"-sandbox",
				"-o", `jsonpath={.spec.containers[?(@.name=="harness")].env[?(@.name=="AGENTIDP_MODEL_NAME")].value}`))
			g.Expect(env).To(Equal("pool-"+ns+"-"+pool+"-lora-python"), "the harness asks for the adapter's route")
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		turn := `{"jsonrpc":"2.0","id":"1","method":"message/send",` +
			`"params":{"message":{"role":"user","parts":[{"kind":"text","text":"Print hello in Python."}],"messageId":"m1"}}}`
		script := fmt.Sprintf(`curl -sS -m 240 -X POST %s `+gatewayAuthShell()+` -H "Content-Type: application/json" -d '%s'`, endpoint, turn)
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPodNameM15, "--", "sh", "-c", script))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring(`"result"`), out)
			g.Expect(out).NotTo(ContainSubstring("mockllm-echo"))
		}, 6*time.Minute, 5*time.Second).Should(Succeed())
		vllm, err := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "deploy/"+pool+"-standalone", "-c", "vllm", "--tail=400"))
		Expect(err).NotTo(HaveOccurred())
		Expect(vllm).To(ContainSubstring("POST /v1/chat/completions"))
	})

	It("scales the pool with an AIBrix PodAutoscaler once the class asks for one", func() {
		_, err := utils.Run(exec.Command("kubectl", "patch", "servingclass", class, "--type=merge", "-p", `{"spec":{"aibrix":{"autoscaler":"KPA"}}}`))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(get("podautoscaler", pool+"-standalone", "{.spec.scalingStrategy}")).To(Equal("KPA"))
			g.Expect(get("hpa", pool+"-standalone", "{.metadata.name}")).To(BeEmpty(), "the pool's own HPA gives way")
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "patch", "modelpool", pool, "--type=merge", "-p", `{"spec":{"autoscaling":{"minReplicas":2}}}`))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(get("deployment", pool+"-standalone", "{.spec.replicas}")).To(Equal("2"), "the PodAutoscaler sets the replica count")
		}, 5*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("unloads the adapter and drops its route when it leaves the pool", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "delete", "managedagent", agent, "--wait=true", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "patch", "modelpool", pool, "--type=json", "-p", `[{"op":"remove","path":"/spec/adapters"}]`))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(get("modeladapter", pool+"-python", "{.metadata.name}")).To(BeEmpty())
			g.Expect(get("modelpool", pool, "{.status.loadedAdapters}")).To(BeEmpty())
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
		out, err := routerChat("pool-" + ns + "-" + pool + "-lora-python")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("error"), "the route is gone")
	})
})
