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
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M23j: builds across the fleet through Kueue's MultiKueue (make fleet-up-multikueue on OCM, or
// make fleet-up-multikueue-karmada, where the operator sends each tenant's worker queues through
// Karmada). A build on a multiKueue kueue-job PipelineClass is one Job in its
// tenant's MultiKueue queue on the hub; Kueue admits it there, sends it to a spoke that admits it
// too, and copies its status back; the build's container publishes to the hub's object store, and its
// export registers on the hub. An openrl build runs the same way, its server, loop and export in the
// dispatched Job's one pod. With one spoke's quota at zero, the next build runs on the other.
var _ = Describe("M23j: MultiKueue builds on the fleet (a build admitted on the hub runs on a spoke)", Ordered, func() {
	const (
		ns      = "e2e-m23j"
		tenant  = "e2e-m23j-tenant"
		class   = "e2e-m23j-fleet"
		check   = "agentidp-fleet"
		spokeEU = "agentidp-spoke-eu"
		spokeUS = "agentidp-spoke-us"
	)
	fleetKubeconfig := os.Getenv("FLEET_KUBECONFIG")
	if fleetKubeconfig == "" {
		fleetKubeconfig = filepath.Join(os.TempDir(), "agentidp-fleet.kubeconfig")
	}
	contextPrefix := os.Getenv("FLEET_CONTEXT_PREFIX")
	if contextPrefix == "" {
		contextPrefix = "kind-"
	}
	spoke := func(cluster string, args ...string) (string, error) {
		return utils.Run(exec.Command("kubectl", append([]string{"--kubeconfig", fleetKubeconfig, "--context", contextPrefix + cluster}, args...)...))
	}
	apply := func(manifest string) {
		GinkgoHelper()
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		out, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), out)
	}
	setQuota := func(cluster, cpu string) {
		GinkgoHelper()
		_, err := spoke(cluster, "patch", "clusterqueue.kueue.x-k8s.io", "agentidp-builds", "--type=json", "-p",
			fmt.Sprintf(`[{"op":"replace","path":"/spec/resourceGroups/0/flavors/0/resources/0/nominalQuota","value":%q}]`, cpu))
		Expect(err).NotTo(HaveOccurred())
	}
	var lanePresent bool
	var run func(name, manifest string) string
	// build makes a ModelBuild on the fleet class and waits for it to succeed, answering the spoke
	// that ran it (its hub Workload's status.clusterName).
	build := func(name string) string {
		GinkgoHelper()
		return run(name, fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelBuild
metadata: {name: %s, namespace: %s}
spec:
  method: unsloth-qlora
  base: {artifactRef: base}
  exports: [{format: lora, target: vllm-dynamic-lora}]
  pipelineRef: stub
  pipelineClassName: %s
`, name, ns, class))
	}
	run = func(name, manifest string) string {
		GinkgoHelper()
		apply(manifest)
		var cluster string
		Eventually(func(g Gomega) {
			// Kueue labels a Job's Workload with the Job's UID, not the Job's own labels.
			uid, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "get", "jobs",
				"-l", "platform.agentidp.io/owner-name="+name, "-o", "jsonpath={.items[0].metadata.uid}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(uid)).NotTo(BeEmpty(), "the build's Job")
			out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "get", "workloads.kueue.x-k8s.io",
				"-l", "kueue.x-k8s.io/job-uid="+strings.TrimSpace(uid), "-o", "jsonpath={.items[0].status.clusterName}"))
			g.Expect(err).NotTo(HaveOccurred())
			cluster = strings.TrimSpace(out)
			g.Expect(cluster).NotTo(BeEmpty(), "dispatched to a worker")
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelbuild", name, "-o",
				`jsonpath={.status.phase}|{.status.conditions[?(@.type=="TrainingComplete")].message}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(HavePrefix("Ready|"), out)
		}, 15*time.Minute, 10*time.Second).Should(Succeed())
		return cluster
	}

	BeforeAll(func() {
		if _, err := os.Stat(fleetKubeconfig); err != nil {
			Skip("fleet lane not bootstrapped (run make fleet-up): " + err.Error())
		}
		out, err := utils.Run(exec.Command("kubectl", "get", "admissioncheck.kueue.x-k8s.io", check,
			"-o", `jsonpath={.status.conditions[?(@.type=="Active")].status}`))
		if err != nil || strings.TrimSpace(out) != "True" {
			Skip("this hub is no MultiKueue manager (run hack/fleet/setup-multikueue.sh after make fleet-up)")
		}
		lanePresent = true
		requireSpokesAvailable(spokeEU, spokeUS)
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err = utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		// The build's one container publishes its exports to the hub's store, through the NodePort
		// setup-multikueue.sh opened, with the store's Secret it copied to every worker.
		apply(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata: {name: %[2]s}
spec: {quotas: {maxGPUs: 0}}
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
---
apiVersion: platform.agentidp.io/v1beta1
kind: PipelineClass
metadata: {name: %[3]s}
spec:
  provider: kueue-job
  kueueJob:
    multiKueue: true
    pipelines:
    - name: stub
      image: docker.io/rclone/rclone:1.75.2
      command: ["/bin/sh", "-c"]
      args:
      - |
        set -e
        i=0
        while [ "$i" -lt "$PARAM_EXPORT_COUNT" ]; do
          echo "{\"stub\": true, \"engine\": \"kueue-job\", \"export\": $i}" |
            rclone rcat "store:models/$PARAM_EXPORT_PREFIX/export-$i/adapter_config.json"
          i=$((i + 1))
        done
      env:
      - {name: HOME, value: /tmp}
      - {name: RCLONE_CONFIG_STORE_TYPE, value: s3}
      - {name: RCLONE_CONFIG_STORE_PROVIDER, value: Minio}
      - {name: RCLONE_CONFIG_STORE_REGION, value: us-east-1}
      - name: RCLONE_CONFIG_STORE_ENDPOINT
        valueFrom: {secretKeyRef: {name: agentidp-object-store, key: endpoint}}
      - {name: RCLONE_CONFIG_STORE_FORCE_PATH_STYLE, value: "true"}
      - {name: RCLONE_CONFIG_STORE_NO_CHECK_BUCKET, value: "true"}
      - name: RCLONE_CONFIG_STORE_ACCESS_KEY_ID
        valueFrom: {secretKeyRef: {name: agentidp-object-store, key: accessKeyId}}
      - name: RCLONE_CONFIG_STORE_SECRET_ACCESS_KEY
        valueFrom: {secretKeyRef: {name: agentidp-object-store, key: secretAccessKey}}
      resources: {requests: {cpu: 100m, memory: 64Mi}, limits: {memory: 128Mi}}
    # An openrl build: the OpenRL server, the loop and the export in the Job's one pod, on the spoke.
    - name: aidp-rl-openrl
      image: %[4]s
      command: [python3, /app/export_adapter.py]
      env:
      - {name: S3_BUCKET, value: models}
      - {name: AWS_DEFAULT_REGION, value: us-east-1}
      - {name: AWS_REQUEST_CHECKSUM_CALCULATION, value: when_required}
      - name: AWS_ENDPOINT_URL
        valueFrom: {secretKeyRef: {name: agentidp-object-store, key: endpoint}}
      - name: AWS_ACCESS_KEY_ID
        valueFrom: {secretKeyRef: {name: agentidp-object-store, key: accessKeyId}}
      - name: AWS_SECRET_ACCESS_KEY
        valueFrom: {secretKeyRef: {name: agentidp-object-store, key: secretAccessKey}}
      resources: {requests: {cpu: 100m, memory: 128Mi}}
      rlServer:
        image: %[5]s
        resources: {requests: {cpu: 500m, memory: 2Gi}}
        loopResources: {requests: {cpu: 100m, memory: 256Mi}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ModelArtifact
metadata: {name: rl-base, namespace: %[1]s}
spec:
  source: {type: huggingface, ref: Qwen/Qwen2.5-0.5B}
  format: safetensors
`, ns, tenant, class, e2eImage("model-onboard"), e2eImage("openrl-server")))

		By("the class is Ready, and the tenant's queue reaches both workers")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "pipelineclass", class,
				"-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True"))
			for _, s := range []string{spokeEU, spokeUS} {
				out, err := spoke(s, "-n", "agentidp-pipelines", "get", "localqueue.kueue.x-k8s.io", "tenant-"+tenant+"-mk",
					"-o", "jsonpath={.spec.clusterQueue}")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(Equal("agentidp-builds"))
			}
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		if !lanePresent {
			return // BeforeAll skipped: no spoke has the agentidp-builds ClusterQueue to restore
		}
		setQuota(spokeEU, "4")
		setQuota(spokeUS, "4")
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "get", "jobs,workloads.kueue.x-k8s.io", "-o", "wide"))
			builds, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelbuilds", "-o",
				`jsonpath={range .items[*]}{.metadata.name}: {.status.phase} {range .status.conditions[*]}{.type}={.reason} {.message}; {end}{"\n"}{end}`))
			_, _ = fmt.Fprintf(GinkgoWriter, "hub:\n%s\nbuilds:\n%s\n", out, builds)
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "pipelineclass", class, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found", "--wait=false"))
	})

	It("runs a build admitted on the hub on a spoke, and its export registers on the hub", func() {
		cluster := build("first")
		Expect(cluster).To(BeElementOf(spokeEU, spokeUS))
		out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-pipelines", "get", "pods",
			"-l", "platform.agentidp.io/owner-name=first", "-o", "name"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(BeEmpty(), "the hub's Job runs no pods: the worker's does")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelbuild", "first",
				"-o", "jsonpath={.status.exportedArtifactRefs[0]}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(BeEmpty())
			phase, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelartifact", strings.TrimSpace(out), "-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(phase).To(Equal("Ready"), "the export the spoke published is in the hub's store, onboarded")
		}, 10*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("runs an openrl build on a spoke: the server, the loop and the export in one dispatched Job", func() {
		cluster := run("rl", fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ModelBuild
metadata: {name: rl, namespace: %s}
spec:
  method: openrl
  base: {artifactRef: rl-base}
  rl:
    image: %s
    command: [python, examples/tiny/tiny_rl.py]
    args: [steps=2]
  exports: [{format: lora, target: vllm-dynamic-lora}]
  pipelineRef: aidp-rl-openrl
  pipelineClassName: %s
`, ns, e2eImage("openrl-tiny-loop"), class))
		Expect(cluster).To(BeElementOf(spokeEU, spokeUS))
		Eventually(func(g Gomega) {
			phase, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "modelartifact", "rl-export-0", "-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(phase).To(Equal("Ready"), "the adapter the spoke trained is in the hub's store, onboarded")
		}, 10*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("runs the next build on the other spoke when one has no quota", func() {
		setQuota(spokeEU, "0")
		Expect(build("second")).To(Equal(spokeUS))
		setQuota(spokeEU, "4")
		setQuota(spokeUS, "0")
		Expect(build("third")).To(Equal(spokeEU))
	})
})
