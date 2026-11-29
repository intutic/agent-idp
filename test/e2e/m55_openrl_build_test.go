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

	"github.com/intutic/agent-idp/test/utils"
)

// M55: OpenRL as an RL provider. A ModelBuild of method openrl runs the tenant's RL loop (here
// upstream's two-step tiny RL example) with an OpenRL server in CPU single-process mode beside it
// in the same pod, bound to loopback; the adapter the loop saved is published as the build's
// export and self-verifies as a ModelArtifact.
var _ = Describe("M55: an RL build on OpenRL (ModelBuild method openrl, the adapter published as a ModelArtifact)", Ordered, func() {
	const ns = "e2e-m55"
	get := func(kind, name, path string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", kind, name, "-o", "jsonpath="+path))
		return strings.TrimSpace(out)
	}

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "delete", "workflows",
			"-l", "platform.agentidp.io/owner-namespace="+ns, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelartifacts,modelbuilds", "-o", "yaml"))
			wf, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "get", "workflows",
				"-l", "platform.agentidp.io/owner-namespace="+ns, "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nworkflows:\n%s\n", out, wf)
		}
	})

	It("trains on CPU, and publishes the adapter as a verified ModelArtifact", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: base, namespace: %[1]s}
spec:
  source: {type: huggingface, ref: Qwen/Qwen2.5-0.5B}
  format: safetensors
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelBuild
metadata: {name: rl, namespace: %[1]s}
spec:
  method: openrl
  base: {artifactRef: base}
  rl:
    image: %[2]s
    command: [python, examples/tiny/tiny_rl.py]
    args: [steps=2]
  exports:
  - {format: lora, target: vllm-dynamic-lora}
  pipelineRef: aidp-rl-openrl
`, ns, e2eImage("openrl-tiny-loop")))
		Eventually(func(g Gomega) {
			g.Expect(get("modelbuild", "rl", "{.status.phase}")).To(Equal("Ready"),
				get("modelbuild", "rl", `{.status.conditions[?(@.type=="TrainingComplete")].message}`))
		}, 15*time.Minute, 10*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(get("modelartifact", "rl-export-0", "{.status.phase}")).To(Equal("Ready"))
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		Expect(get("modelartifact", "rl-export-0", "{.spec.source.ref}")).To(Equal("s3://models/builds/" + ns + "/rl/export-0"))
	})

	It("runs the same build on a kueue-job class: server, loop and export in one Job that Kueue admits", func() {
		const class = "e2e-m55-kueue-job"
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "pipelineclass", class, "--ignore-not-found", "--wait=false"))
		})
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: PipelineClass
metadata: {name: %[2]s}
spec:
  provider: kueue-job
  kueueJob:
    pipelines:
    - name: aidp-rl-openrl
      image: %[3]s
      command: [python3, /app/export_adapter.py]
      env:
      - {name: S3_BUCKET, value: models}
      - {name: AWS_ENDPOINT_URL, value: "http://minio.agentidp-system.svc.cluster.local:9000"}
      - {name: AWS_DEFAULT_REGION, value: us-east-1}
      - {name: AWS_REQUEST_CHECKSUM_CALCULATION, value: when_required}
      - name: AWS_ACCESS_KEY_ID
        valueFrom: {secretKeyRef: {name: agentidp-object-store, key: accessKeyId}}
      - name: AWS_SECRET_ACCESS_KEY
        valueFrom: {secretKeyRef: {name: agentidp-object-store, key: secretAccessKey}}
      resources: {requests: {cpu: 100m, memory: 128Mi}}
      rlServer:
        image: %[4]s
        resources: {requests: {cpu: 500m, memory: 2Gi}}
        loopResources: {requests: {cpu: 100m, memory: 256Mi}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelBuild
metadata: {name: rl-kj, namespace: %[1]s}
spec:
  method: openrl
  base: {artifactRef: base}
  rl:
    image: %[5]s
    command: [python, examples/tiny/tiny_rl.py]
    args: [steps=2]
  exports:
  - {format: lora, target: vllm-dynamic-lora}
  pipelineRef: aidp-rl-openrl
  pipelineClassName: %[2]s
`, ns, class, e2eImage("model-onboard"), e2eImage("openrl-server"), e2eImage("openrl-tiny-loop")))
		Eventually(func(g Gomega) {
			g.Expect(get("modelbuild", "rl-kj", "{.status.phase}")).To(Equal("Ready"),
				get("modelbuild", "rl-kj", `{.status.conditions[?(@.type=="TrainingComplete")].message}`))
		}, 15*time.Minute, 10*time.Second).Should(Succeed())
		By("one Job, labelled with a Kueue queue, ran the build: no Workflow")
		out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "get", "jobs", "-l", "platform.agentidp.io/owner-name=rl-kj",
			"-o", `jsonpath={range .items[*]}{.metadata.labels.kueue\.x-k8s\.io/queue-name}|{.spec.template.spec.initContainers[*].name}{"\n"}{end}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Split(strings.TrimSpace(out), "\n")).To(ConsistOf(MatchRegexp(`^.+\|openrl-server loop$`)))
		wf, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "get", "workflows", "-l", "platform.agentidp.io/owner-name=rl-kj", "-o", "name"))
		Expect(strings.TrimSpace(wf)).To(BeEmpty())
		Eventually(func(g Gomega) {
			g.Expect(get("modelartifact", "rl-kj-export-0", "{.status.phase}")).To(Equal("Ready"))
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		Expect(get("modelartifact", "rl-kj-export-0", "{.spec.source.ref}")).To(Equal("s3://models/builds/" + ns + "/rl-kj/export-0"))
	})

	It("refuses a loop without method openrl", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelBuild
metadata: {name: bad, namespace: %s}
spec:
  method: unsloth-lora
  base: {artifactRef: base}
  rl: {image: x, command: [x]}
  exports: [{format: lora, target: vllm}]
  pipelineRef: aidp-rl-openrl
`, ns))
		out, err := utils.Run(cmd)
		Expect(err).To(HaveOccurred())
		Expect(out + err.Error()).To(ContainSubstring("rl is set exactly when method is openrl"))
	})
})
