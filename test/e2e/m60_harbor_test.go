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
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M60 (provider-hub part 2, slice 15): Harbor evaluations in platform sandboxes, through a
// SandboxService of the Native flavor.
//   - a Job runs `harbor run` with the oracle agent on the runner image's two example tasks; each
//     trial is a gVisor sandbox from the task's image, both rewards are 1, and no sandbox is left;
//   - the Native API refuses a caller without a token and an image outside native.images, a
//     service without auth, and Root on a runtime that shares the host kernel; it counts its
//     sandboxes and stops at maxSandboxes.
var _ = Describe("M60: Harbor evaluations in Native sandboxes", Ordered, func() {
	const (
		ns     = "e2e-m60"
		tenant = "e2e-m60"
		probe  = "e2e-m60-probe"
		svcURL = "http://evals-sandbox-server.e2e-m60.svc.cluster.local"
	)
	condition := func(kind, name, condType string) string {
		out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", kind, name, "-o",
			fmt.Sprintf(`jsonpath={.status.conditions[?(@.type=="%[1]s")].status}|{.status.conditions[?(@.type=="%[1]s")].reason}|{.status.conditions[?(@.type=="%[1]s")].message}`, condType)))
		return out
	}
	// api calls the service from the probe pod, with the harbor ServiceAccount's token unless anon.
	api := func(method, path, body string, anon bool) (int, string) {
		auth := `-H "Authorization: Bearer $(cat /t/token)"`
		if anon {
			auth = ""
		}
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", probe, "--", "sh", "-c",
			fmt.Sprintf(`curl -s -m 120 -o /tmp/out -w '%%{http_code}' -X %s %s%s %s -d '%s'; echo; cat /tmp/out`, method, svcURL, path, auth, body)))
		Expect(err).NotTo(HaveOccurred(), out)
		status, rest, _ := strings.Cut(strings.TrimSpace(out), "\n")
		var code int
		_, _ = fmt.Sscanf(status, "%d", &code)
		return code, rest
	}

	BeforeAll(func() {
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
apiVersion: v1
kind: ServiceAccount
metadata: {name: harbor, namespace: %[1]s}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: evals, namespace: %[1]s}
spec:
  flavor: Native
  native: {user: Root, images: ["docker.io/library/busybox:"]}
  callers: [%[1]s]
  auth: {serviceAccounts: [{namespace: %[1]s, name: harbor}]}
  maxSandboxes: 2
  idleTTLSeconds: 600
  tenantRef: %[2]s
---
apiVersion: v1
kind: Pod
metadata: {name: %[3]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  serviceAccountName: harbor
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"], volumeMounts: [{name: t, mountPath: /t}]}
  volumes:
  - {name: t, projected: {sources: [{serviceAccountToken: {audience: agentidp-sandbox, path: token}}]}}
`, ns, tenant, probe))
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+probe, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(condition("sandboxservice", "evals", "Ready")).To(HavePrefix("True|"))
		}, 4*time.Minute, 5*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxservices,sandboxes.agents.x-k8s.io,jobs,pods", "-o", "wide"))
			logs, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "deploy/evals-sandbox-server", "--tail=40"))
			job, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "job/oracle", "--tail=60"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nserver:\n%s\njob:\n%s\n", out, logs, job)
		}
	})

	It("runs a Harbor job's trials in gVisor sandboxes, one per trial, and leaves none behind", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: batch/v1
kind: Job
metadata: {name: oracle, namespace: %[1]s}
spec:
  backoffLimit: 0
  template:
    spec:
      serviceAccountName: harbor
      automountServiceAccountToken: false
      restartPolicy: Never
      containers:
      - name: harbor
        image: %[2]s
        args: ["-p", "/opt/agentidp-harbor/tasks", "-a", "oracle", "-n", "2"]
        env:
        - {name: AGENTIDP_SANDBOX_URL, value: %[3]q}
        - {name: AGENTIDP_SANDBOX_TOKEN_FILE, value: /var/run/agentidp/token}
        volumeMounts: [{name: token, mountPath: /var/run/agentidp}]
      volumes:
      - {name: token, projected: {sources: [{serviceAccountToken: {audience: agentidp-sandbox, expirationSeconds: 3600, path: token}}]}}
`, ns, e2eImage("harbor-runner"), svcURL))
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "job/oracle", "--for=condition=Complete", "--timeout=600s"))
		Expect(err).NotTo(HaveOccurred())
		msg, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "job-name=oracle", "-o",
			"jsonpath={.items[0].status.containerStatuses[0].state.terminated.message}"))
		Expect(err).NotTo(HaveOccurred())
		var summary struct {
			Trials, Rewarded, Errors int
			MeanReward               *float64
			HarborExitCode           int
		}
		Expect(json.Unmarshal([]byte(msg), &summary)).To(Succeed(), msg)
		Expect(summary.Trials).To(Equal(2), msg)
		Expect(summary.Errors).To(BeZero(), msg)
		Expect(summary.MeanReward).NotTo(BeNil(), msg)
		Expect(*summary.MeanReward).To(Equal(1.0), msg)

		logs, err := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "deploy/evals-sandbox-server"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Count(logs, `"msg":"sandbox created"`)).To(Equal(2), "one sandbox per trial")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxes.agents.x-k8s.io", "-o", "name"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "Harbor's stop deletes each trial's sandbox")
		}, time.Minute, 5*time.Second).Should(Succeed())
	})

	It("serves its API only to its callers, from allowed images, up to maxSandboxes, in gVisor as root", func() {
		code, body := api("POST", "/v1/sandboxes", `{}`, true)
		Expect(code).To(Equal(401), body)
		code, body = api("POST", "/v1/sandboxes", `{"image":"evil.example/miner:1"}`, false)
		Expect(code).To(Equal(403), body)

		code, body = api("POST", "/v1/sandboxes", `{"image":"busybox:1.37"}`, false)
		Expect(code).To(Equal(201), body)
		var created struct{ ID string }
		Expect(json.Unmarshal([]byte(body), &created)).To(Succeed())
		code, body = api("POST", "/v1/sandboxes/"+created.ID+"/exec", `{"command":"cat /proc/version; id -u","timeoutSeconds":60}`, false)
		Expect(code).To(Equal(200), body)
		Expect(body).To(And(ContainSubstring("gvisor"), ContainSubstring(`0\n`)), "the default runtime is gVisor, and native.user Root runs as 0")
		code, body = api("PUT", "/v1/sandboxes/"+created.ID+"/files?path=/tmp/in.txt", `payload`, false)
		Expect(code).To(Equal(204), body)
		code, body = api("GET", "/v1/sandboxes/"+created.ID+"/files?path=/tmp/in.txt", ``, false)
		Expect(code).To(Equal(200), body)
		Expect(body).To(Equal("payload"))

		Eventually(func(g Gomega) {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxservice", "evals", "-o", "jsonpath={.status.activeSandboxes}"))
			g.Expect(out).To(Equal("1"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
		code, _ = api("POST", "/v1/sandboxes", `{}`, false)
		Expect(code).To(Equal(201))
		code, body = api("POST", "/v1/sandboxes", `{}`, false)
		Expect(code).To(Equal(429), body)
	})

	It("refuses a Native service without auth, and Root where it would share the host kernel", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: open, namespace: %s}
spec: {flavor: Native, native: {}, callers: [%s]}
`, ns, ns))
		out, err := utils.Run(cmd)
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring("the Native flavor needs auth"))

		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: rootrunc, namespace: %[1]s}
spec:
  flavor: Native
  native: {user: Root}
  runtime: runc
  callers: [%[1]s]
  auth: {serviceAccounts: [{namespace: %[1]s, name: harbor}]}
`, ns))
		Eventually(func(g Gomega) {
			g.Expect(condition("sandboxservice", "rootrunc", "Ready")).To(And(HavePrefix("False|Invalid|"), ContainSubstring("runc shares the host kernel")))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
	})
})
