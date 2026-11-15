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
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M59 (provider-hub part 2, slice 14): the chart on OpenShift's APIs, checked where they are
// served (the MicroShift lane, hack/lanes/microshift-up.sh; OKD by hand). Skipped elsewhere.
//   - the operator's pod runs under restricted-v2 with a user ID from its namespace's range;
//   - the API answers through its passthrough Route;
//   - a runc SandboxService's sandbox resolves a name through openshift-dns;
//   - a gVisor class reports that CRI-O before 1.37 cannot run it.
var _ = Describe("M59: on OpenShift APIs", Ordered, func() {
	const (
		ns       = "e2e-m59"
		probe    = "e2e-m59-curl"
		operator = "agentidp-system"
	)

	BeforeAll(func() {
		if out, err := utils.Run(exec.Command("kubectl", "api-resources", "--api-group=security.openshift.io", "-o", "name")); err != nil || !strings.Contains(out, "securitycontextconstraints") {
			Skip("this cluster serves no security.openshift.io: M59 runs on the MicroShift lane (hack/lanes/microshift-up.sh) or OpenShift")
		}
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "sandboxclass", "e2e-m59-gvisor", "--ignore-not-found"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "runtimeclass", "e2e-m59-gvisor", "--ignore-not-found"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", "e2e-m59", "--ignore-not-found"))
	})

	It("runs the operator under restricted-v2 with a user ID from its namespace's range", func() {
		out, err := utils.Run(exec.Command("kubectl", "-n", operator, "get", "pods", "-l", "control-plane=controller-manager", "-o",
			`jsonpath={.items[0].metadata.annotations.openshift\.io/scc}|{.items[0].spec.containers[0].securityContext.runAsUser}`))
		Expect(err).NotTo(HaveOccurred())
		scc, uid, _ := strings.Cut(out, "|")
		Expect(scc).To(Equal("restricted-v2"))
		rng, err := utils.Run(exec.Command("kubectl", "get", "ns", operator, "-o", `jsonpath={.metadata.annotations.openshift\.io/sa\.scc\.uid-range}`))
		Expect(err).NotTo(HaveOccurred())
		start, size, ok := strings.Cut(strings.TrimSpace(rng), "/")
		Expect(ok).To(BeTrue(), "namespace uid range %q", rng)
		lo, _ := strconv.Atoi(start)
		n, _ := strconv.Atoi(size)
		got, err := strconv.Atoi(uid)
		Expect(err).NotTo(HaveOccurred(), "the SCC assigns runAsUser; got %q", uid)
		Expect(got).To(And(BeNumerically(">=", lo), BeNumerically("<", lo+n)))
	})

	It("answers the API through its passthrough Route", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata: {name: %s, namespace: %s}
spec:
  restartPolicy: Never
  securityContext: {runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
  containers:
  - name: curl
    image: "curlimages/curl:8.11.1"
    command: ["sleep", "7200"]
    securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
`, probe, ns))
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+probe, "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())
		host, err := utils.Run(exec.Command("kubectl", "-n", operator, "get", "route", "agentidp-api", "-o", "jsonpath={.spec.host}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(host).NotTo(BeEmpty())
		router, err := utils.Run(exec.Command("kubectl", "-n", "openshift-ingress", "get", "svc", "router-internal-default", "-o", "jsonpath={.spec.clusterIP}"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", probe, "--", "curl", "-sk", "-m", "10", "-o", "/dev/null",
				"-w", "%{http_code}", "--resolve", host+":443:"+router, "https://"+host+"/healthz"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("200"))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("resolves a name through openshift-dns from a runc sandbox", func() {
		// The service's default runtime is gVisor, which CRI-O 1.35 cannot run, and a sandbox has no
		// egress (DNS included) unless egressCIDRs lists one.
		applyManifestM15(fmt.Sprintf(`
---
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata: {name: e2e-m59}
spec: {}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: tf, namespace: %[1]s}
spec:
  flavor: TrueForge
  trueForge: {tenantName: acme}
  callers: [%[1]s]
  runtime: runc
  egressCIDRs: ["192.0.2.0/24"]
  idleTTLSeconds: 120
  maxSandboxes: 1
  tenantRef: e2e-m59
`, ns))
		url := "http://tf-sandbox-server." + ns + ".svc.cluster.local"
		id := "acme.0b6a7d0e-1c2d-4e3f-8a9b-0c1d2e3f4a5b"
		raw, _ := json.Marshal(map[string]any{"sandbox_id": id, "command": "getent hosts kubernetes.default.svc.cluster.local", "timeout": 60})
		Eventually(func(g Gomega) {
			c := exec.Command("kubectl", "-n", ns, "exec", "-i", probe, "--", "sh", "-c",
				`curl -sS -m 200 -X POST '`+url+`/exec' -H 'Content-Type: application/json' --data-binary @-`)
			c.Stdin = strings.NewReader(string(raw))
			out, err := utils.Run(c)
			g.Expect(err).NotTo(HaveOccurred(), out)
			var v struct {
				Success  bool `json:"success"`
				Response struct {
					ExitCode int    `json:"exitCode"`
					Result   string `json:"result"`
				} `json:"response"`
			}
			g.Expect(json.Unmarshal([]byte(out), &v)).To(Succeed(), out)
			g.Expect(v.Success).To(BeTrue(), out)
			g.Expect(v.Response.ExitCode).To(Equal(0), v.Response.Result)
			g.Expect(v.Response.Result).To(ContainSubstring("kubernetes.default.svc.cluster.local"))
		}, 6*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("reports a gVisor class as unrunnable on CRI-O before 1.37", func() {
		applyManifestM15(`
---
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata: {name: e2e-m59-gvisor}
handler: runsc
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxClass
metadata: {name: e2e-m59-gvisor}
spec: {provider: agent-sandbox, agentSandbox: {runtimeClassName: e2e-m59-gvisor}}
`)
		rt, err := utils.Run(exec.Command("kubectl", "get", "nodes", "-o", "jsonpath={.items[0].status.nodeInfo.containerRuntimeVersion}"))
		Expect(err).NotTo(HaveOccurred())
		if !strings.HasPrefix(rt, "cri-o://1.3") || strings.HasPrefix(rt, "cri-o://1.37") || strings.HasPrefix(rt, "cri-o://1.38") || strings.HasPrefix(rt, "cri-o://1.39") {
			Skip("the node runs " + rt + ": the rule is for CRI-O before 1.37")
		}
		Eventually(func(g Gomega) {
			out, _ := utils.Run(exec.Command("kubectl", "get", "sandboxclass", "e2e-m59-gvisor", "-o",
				`jsonpath={.status.conditions[?(@.type=="Ready")].status}|{.status.conditions[?(@.type=="Ready")].reason}`))
			g.Expect(out).To(Equal("False|RuntimeUnsupportedByNodeRuntime"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
	})
})
