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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M60d (provider hub, part 3): Harbor's compose tasks and image builds in a Docker sandbox, a
// Native service with native.docker on a Kata class. The runner image's compose task builds its
// main service from a Dockerfile and starts it beside a Redis service; the oracle answers through
// the compose network. Where no Kata RuntimeClass has a node (kind without KVM) it skips; the
// GCE KVM lane runs it.
var _ = Describe("M60d: Harbor compose tasks in Docker sandboxes", Ordered, func() {
	const (
		ns     = "e2e-m60d"
		tenant = "e2e-m60d"
	)
	kataRC := cmp.Or(os.Getenv("E2E_KATA_RUNTIMECLASS"), "kata-qemu-runtime-rs")
	get := func(kind, name, path string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", kind, name, "-o", "jsonpath="+path))
		return strings.TrimSpace(out)
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "get", "runtimeclass", kataRC)); err != nil {
			Skip(fmt.Sprintf("no RuntimeClass %s here: Docker sandboxes run on the KVM lane", kataRC))
		}
		if nodes, _ := utils.Run(exec.Command("kubectl", "get", "nodes", "-l", "katacontainers.io/kata-runtime=true", "-o", "name")); strings.TrimSpace(nodes) == "" {
			Skip("no Kata node here")
		}
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM15(fmt.Sprintf(`
---
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata: {name: %[2]s}
spec: {}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: e2e-m60d-kata}
spec:
  provider: agent-sandbox
  isolation: Sandboxed
  agentSandbox: {runtimeClassName: %[3]s}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: harbor, namespace: %[1]s}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: docker, namespace: %[1]s}
spec:
  flavor: Native
  className: e2e-m60d-kata
  native: {user: Root, egress: Internet, docker: true, images: ["docker.io/library/docker:"]}
  callers: [%[1]s]
  auth: {serviceAccounts: [{namespace: %[1]s, name: harbor}]}
  resources: {limits: {cpu: "2", memory: 4Gi}}
  maxSandboxes: 1
  idleTTLSeconds: 900
  tenantRef: %[2]s
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: docker-on-gvisor, namespace: %[1]s}
spec:
  flavor: Native
  runtime: gvisor
  native: {user: Root, docker: true}
  callers: [%[1]s]
  auth: {serviceAccounts: [{namespace: %[1]s, name: harbor}]}
  tenantRef: %[2]s
`, ns, tenant, kataRC))
		Eventually(func(g Gomega) {
			g.Expect(get("sandboxservice", "docker", `{.status.conditions[?(@.type=="Ready")].status}`)).To(Equal("True"))
		}, 4*time.Minute, 5*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "sandboxclass", "e2e-m60d-kata", "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxservices,sandboxes.agents.x-k8s.io,jobs,pods", "-o", "wide"))
			job, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "job/compose", "--tail=80"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\njob:\n%s\n", out, job)
		}
	})

	It("refuses Docker sandboxes where a privileged container would share the host's kernel", func() {
		Eventually(func(g Gomega) {
			g.Expect(get("sandboxservice", "docker-on-gvisor", `{.status.conditions[?(@.type=="Ready")].message}`)).
				To(ContainSubstring("not Kata"))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
	})

	It("builds and composes a task's services in one Docker sandbox, and the trial passes", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: batch/v1
kind: Job
metadata: {name: compose, namespace: %[1]s}
spec:
  backoffLimit: 0
  template:
    metadata: {labels: {platform.agentidp.io/eval-runner: "true"}}
    spec:
      serviceAccountName: harbor
      automountServiceAccountToken: false
      restartPolicy: Never
      containers:
      - name: harbor
        image: %[2]s
        args: ["-p", "/opt/agentidp-harbor/compose-tasks", "-a", "oracle", "-n", "1", "--job-name", "compose"]
        env:
        - {name: AGENTIDP_SANDBOX_URL, value: "http://docker-sandbox-server.%[1]s.svc.cluster.local"}
        - {name: AGENTIDP_SANDBOX_TOKEN_FILE, value: /var/run/agentidp/token}
        volumeMounts: [{name: token, mountPath: /var/run/agentidp}]
      volumes:
      - {name: token, projected: {sources: [{serviceAccountToken: {audience: agentidp-sandbox, expirationSeconds: 3600, path: token}}]}}
`, ns, e2eImage("harbor-runner")))
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "job/compose", "--for=condition=Complete", "--timeout=1500s"))
		Expect(err).NotTo(HaveOccurred())
		summary, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pod", "-l", "job-name=compose",
			"-o", "jsonpath={.items[0].status.containerStatuses[0].state.terminated.message}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(summary).To(ContainSubstring(`"trials": 1`))
		Expect(summary).To(ContainSubstring(`"meanReward": 1.0`), summary)
		Eventually(func() string {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxes.agents.x-k8s.io", "-o", "name"))
			return strings.TrimSpace(out)
		}, 2*time.Minute, 5*time.Second).Should(BeEmpty(), "the trial's Docker sandbox is deleted")
	})
})
