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
	"regexp"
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
//
// copyObjectStoreSecret copies the platform's object-store credentials into ns, for a runner that
// uploads its results.
func copyObjectStoreSecret(ns string) {
	GinkgoHelper()
	out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "get", "secret", "agentidp-object-store", "-o", "json"))
	Expect(err).NotTo(HaveOccurred(), out)
	var sec struct{ Data map[string]string }
	Expect(json.Unmarshal([]byte(out), &sec)).To(Succeed())
	applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: object-store, namespace: %s}
data: {accessKeyId: %s, secretAccessKey: %s}
`, ns, sec.Data["accessKeyId"], sec.Data["secretAccessKey"]))
}

// resultsEnv is a runner's environment for uploading its results to the platform's MinIO (pods
// labelled platform.agentidp.io/eval-runner reach it).
var resultsEnv = `        - {name: AGENTIDP_RESULTS_URL, value: "s3://` + objectStoreBucket() + `/evals"}
        - {name: AWS_ENDPOINT_URL, value: "http://minio.agentidp-system.svc.cluster.local:9000"}
        - {name: AWS_ACCESS_KEY_ID, valueFrom: {secretKeyRef: {name: object-store, key: accessKeyId}}}
        - {name: AWS_SECRET_ACCESS_KEY, valueFrom: {secretKeyRef: {name: object-store, key: secretAccessKey}}}`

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
		copyObjectStoreSecret(ns)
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
    metadata: {labels: {platform.agentidp.io/eval-runner: "true"}}
    spec:
      serviceAccountName: harbor
      automountServiceAccountToken: false
      restartPolicy: Never
      containers:
      - name: harbor
        image: %[2]s
        args: ["-p", "/opt/agentidp-harbor/tasks", "-a", "oracle", "-n", "2", "--job-name", "oracle-run"]
        env:
        - {name: AGENTIDP_SANDBOX_URL, value: %[3]q}
        - {name: AGENTIDP_SANDBOX_TOKEN_FILE, value: /var/run/agentidp/token}
        - {name: AGENTIDP_NAMESPACE, value: %[1]s}
%[4]s
        volumeMounts: [{name: token, mountPath: /var/run/agentidp}]
      volumes:
      - {name: token, projected: {sources: [{serviceAccountToken: {audience: agentidp-sandbox, expirationSeconds: 3600, path: token}}]}}
`, ns, e2eImage("harbor-runner"), svcURL, resultsEnv))
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "job/oracle", "--for=condition=Complete", "--timeout=600s"))
		Expect(err).NotTo(HaveOccurred())
		msg, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "job-name=oracle", "-o",
			"jsonpath={.items[0].status.containerStatuses[0].state.terminated.message}"))
		Expect(err).NotTo(HaveOccurred())
		var summary struct {
			Trials, Rewarded, Errors int
			MeanReward               *float64
			HarborExitCode           int
			Results                  []string
		}
		Expect(json.Unmarshal([]byte(msg), &summary)).To(Succeed(), msg)
		Expect(summary.Trials).To(Equal(2), msg)
		Expect(summary.Errors).To(BeZero(), msg)
		Expect(summary.MeanReward).NotTo(BeNil(), msg)
		Expect(*summary.MeanReward).To(Equal(1.0), msg)
		prefix := objectStoreBucket() + "/evals/" + ns + "/oracle-run"
		Expect(summary.Results).To(Equal([]string{"s3://" + prefix + "/"}), msg)
		stored, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deploy/minio", "--", "ls", "/data/"+prefix))
		Expect(err).NotTo(HaveOccurred(), stored)
		Expect(stored).To(And(ContainSubstring("summary.json"), ContainSubstring("write-greeting__"), ContainSubstring("sum-numbers__")),
			"each trial's directory and the run's summary are in the object store")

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
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deployment/usage-postgres", "--", "psql", "-U", "usage", "-d", "usage",
				"-Atc", "SELECT tenant, sum(value) FROM usage_events WHERE agent = 'ss-"+ns+"-evals' AND meter = 'sandbox_seconds' GROUP BY tenant"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(MatchRegexp(`^`+tenant+`\|[1-9][0-9]*`), "Native sandboxes are billed to the service's tenant")
		}, 3*time.Minute, 10*time.Second).Should(Succeed())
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

// M60 on a substrate class: a Native service whose sandboxes are Agent Substrate actors. The
// server makes a template per image: a Harbor oracle job's tasks name python by tag, the plug-in
// pins it by digest (Substrate runs only those), each trial runs in an actor of its own, Harbor's
// verifier downloads its results through the relay (GET /files), and the actors are deleted. A
// NonRoot service's commands run as the sandbox user (the daemon drops to it inside the actor),
// and native.gateway lets an actor reach the gateway by name.
var _ = Describe("M60: Harbor evaluations in Native sandboxes on a substrate class", Ordered, func() {
	const (
		ns     = "e2e-m60s"
		tenant = "e2e-m60s"
		probe  = "e2e-m60s-probe"
		class  = "substrate-gvisor"
		svcURL = "http://evals-sandbox-server.e2e-m60s.svc.cluster.local"
		nrURL  = "http://nonroot-sandbox-server.e2e-m60s.svc.cluster.local"
	)
	api := func(base, method, path, body string) (int, string) {
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", probe, "--", "sh", "-c",
			fmt.Sprintf(`curl -s -m 300 -o /tmp/out -w '%%{http_code}' -X %s %s%s -H "Authorization: Bearer $(cat /t/token)" -d '%s'; echo; cat /tmp/out`,
				method, base, path, body)))
		Expect(err).NotTo(HaveOccurred(), out)
		status, rest, _ := strings.Cut(strings.TrimSpace(out), "\n")
		var code int
		_, _ = fmt.Sscanf(status, "%d", &code)
		return code, rest
	}

	BeforeAll(func() {
		out, err := utils.Run(exec.Command("kubectl", "get", "sandboxclass", class, "-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`))
		if err != nil || out != "True" {
			Skip("SandboxClass " + class + " is not Ready on this cluster: " + out)
		}
		image := pushToKindRegistry("python:3.12-slim-bookworm", "e2e-sandbox-python:3.12-slim-bookworm")
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err = utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(ns, "")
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
  className: %[4]s
  image: %[5]q
  native: {user: Root, images: ["docker.io/library/python"]}
  callers: [%[1]s]
  auth: {serviceAccounts: [{namespace: %[1]s, name: harbor}]}
  maxSandboxes: 2
  idleTTLSeconds: 600
  tenantRef: %[2]s
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: nonroot, namespace: %[1]s}
spec:
  flavor: Native
  className: %[4]s
  image: %[5]q
  native: {gateway: true}
  callers: [%[1]s]
  auth: {serviceAccounts: [{namespace: %[1]s, name: harbor}]}
  maxSandboxes: 1
  idleTTLSeconds: 600
  tenantRef: %[2]s
---
# The runner pins the tasks' image tag through Docker Hub's API: it needs the internet (the
# onboarded namespace's pinholes allow only DNS and the platform).
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: eval-runner-internet, namespace: %[1]s}
spec:
  podSelector: {matchLabels: {platform.agentidp.io/eval-runner: "true"}}
  policyTypes: [Egress]
  egress:
  - to: [{ipBlock: {cidr: 0.0.0.0/0, except: [10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 169.254.0.0/16]}}]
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
`, ns, tenant, probe, class, image))
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+probe, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		for _, svc := range []string{"evals", "nonroot"} {
			Eventually(func(g Gomega) {
				out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxservice", svc, "-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`))
				g.Expect(out).To(Equal("True"))
			}, 5*time.Minute, 5*time.Second).Should(Succeed())
		}
	})

	AfterAll(func() {
		if CurrentSpecReport().Failed() {
			logs, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "deploy/evals-sandbox-server", "--tail=40"))
			job, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "job/oracle", "--tail=60"))
			_, _ = fmt.Fprintf(GinkgoWriter, "server:\n%s\njob:\n%s\n", logs, job)
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found"))
	})

	It("runs a Harbor job's trials in actors from per-image templates, pinning the tasks' image by digest", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: batch/v1
kind: Job
metadata: {name: oracle, namespace: %[1]s}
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
        args: ["-p", "/opt/agentidp-harbor/tasks", "-a", "oracle", "-n", "2"]
        env:
        - {name: AGENTIDP_SANDBOX_URL, value: %[3]q}
        - {name: AGENTIDP_SANDBOX_TOKEN_FILE, value: /var/run/agentidp/token}
        volumeMounts: [{name: token, mountPath: /var/run/agentidp}]
      volumes:
      - {name: token, projected: {sources: [{serviceAccountToken: {audience: agentidp-sandbox, expirationSeconds: 3600, path: token}}]}}
`, ns, e2eImage("harbor-runner"), svcURL))
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "job/oracle", "--for=condition=Complete", "--timeout=900s"))
		Expect(err).NotTo(HaveOccurred())
		msg, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "job-name=oracle", "-o",
			"jsonpath={.items[0].status.containerStatuses[0].state.terminated.message}"))
		Expect(err).NotTo(HaveOccurred())
		var summary struct {
			Trials, Errors int
			MeanReward     *float64
		}
		Expect(json.Unmarshal([]byte(msg), &summary)).To(Succeed(), msg)
		Expect(summary.Trials).To(Equal(2), msg)
		Expect(summary.Errors).To(BeZero(), msg)
		Expect(summary.MeanReward).NotTo(BeNil(), msg)
		Expect(*summary.MeanReward).To(Equal(1.0), "both trials ran, and the verifier's reward came back through the relay: "+msg)

		logs, err := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "deploy/evals-sandbox-server"))
		Expect(err).NotTo(HaveOccurred())
		// Distinct sandboxes, by id: on Substrate the actor's creation and the API's answer each log one.
		ids := func(msg string) map[string]bool {
			seen := map[string]bool{}
			for line := range strings.Lines(logs) {
				if strings.Contains(line, `"msg":"`+msg+`"`) {
					if m := regexp.MustCompile(`"sandbox":"([0-9a-f-]{36})"`).FindStringSubmatch(line); m != nil {
						seen[m[1]] = true
					}
				}
			}
			return seen
		}
		created := ids("sandbox created")
		Expect(created).To(HaveLen(2), "one actor per trial")
		Expect(ids("sandbox deleted")).To(Equal(created), "Harbor's stop deletes each trial's actor")
	})

	It("runs a NonRoot service's commands as the sandbox user, and reaches the gateway by name", func() {
		code, body := api(nrURL, "POST", "/v1/sandboxes", `{}`)
		Expect(code).To(Equal(201), body)
		var created struct{ ID string }
		Expect(json.Unmarshal([]byte(body), &created)).To(Succeed())
		code, body = api(nrURL, "POST", "/v1/sandboxes/"+created.ID+"/exec",
			`{"command":"id -u; python3 -c \"import urllib.request as u, urllib.error as e\ntry: u.urlopen(\\\"http://agentidp-gateway.agentidp-system.svc.cluster.local/llm/v1/models\\\", timeout=20)\nexcept e.HTTPError as x: print(\\\"gateway\\\", x.code)\"","timeoutSeconds":120}`)
		Expect(code).To(Equal(200), body)
		Expect(body).To(And(ContainSubstring(`65532\n`), ContainSubstring("gateway 401")), "NonRoot runs as the sandbox user; the gateway answers (401 without a key)")
		code, body = api(nrURL, "PUT", "/v1/sandboxes/"+created.ID+"/files?path=note.txt", "mine")
		Expect(code).To(Equal(204), body)
		code, body = api(nrURL, "POST", "/v1/sandboxes/"+created.ID+"/exec", `{"command":"echo more >> note.txt && stat -c %u note.txt"}`)
		Expect(code).To(Equal(200), body)
		Expect(body).To(ContainSubstring(`65532\n`), "an uploaded file belongs to the sandbox user")
		code, _ = api(nrURL, "DELETE", "/v1/sandboxes/"+created.ID, "")
		Expect(code).To(Equal(204))
	})
})

// M60, nightly: Harbor's own model-calling agent, Terminus-2, which runs in the runner and types
// into the trial's sandbox through tmux (installed there by Terminus). Its model is the platform's,
// through the gateway on a key minted for the run (an External ManagedAgent with a budget), and the
// spend lands on that key.
var _ = Describe("M60: [nightly] Harbor's Terminus-2 agent on the platform's model", Ordered, func() {
	const (
		ns     = "e2e-m60t"
		tenant = "e2e-m60t"
		probe  = "e2e-m60t-probe"
		run    = "terminus-run"
	)
	var keySecret string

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
  image: docker.io/library/python:3.12-slim-bookworm
  native: {user: Root, egress: Internet, images: ["docker.io/library/python:"]}
  resources: {requests: {cpu: 250m, memory: 512Mi}, limits: {cpu: "2", memory: 2Gi}}
  callers: [%[1]s]
  auth: {serviceAccounts: [{namespace: %[1]s, name: harbor}]}
  maxSandboxes: 1
  idleTTLSeconds: 1800
  tenantRef: %[2]s
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %[4]s, namespace: %[1]s}
spec:
  tenantRef: %[2]s
  harness: {type: External, external: {url: "https://terminus.invalid/"}}
  model: {backend: ExternalAPI, provider: openai, model: mockllm}
  guardrails: {costCeilingUSD: "1000"}  # mockllm bills $0.01 a token; Terminus's prompts are long
---
apiVersion: v1
kind: ConfigMap
metadata: {name: greeting, namespace: %[1]s}
data:
  task.toml: |
    version = "1.0"
    [verifier]
    timeout_sec = 120.0
    [agent]
    timeout_sec = 600.0
    [environment]
    docker_image = "python:3.12-slim-bookworm"
  instruction.md: |
    Write the line hello from a sandbox to /app/greeting.txt.
    mockllm-call-shell: mkdir -p /app && echo 'hello from a sandbox' > /app/greeting.txt
  test.sh: |
    #!/bin/sh
    mkdir -p /logs/verifier
    if [ "$(cat /app/greeting.txt 2>/dev/null)" = "hello from a sandbox" ]; then echo 1; else echo 0; fi > /logs/verifier/reward.txt
---
apiVersion: v1
kind: Pod
metadata: {name: %[3]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"]}
`, ns, tenant, probe, run))
		Eventually(func(g Gomega) {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagent", run, "-o", "jsonpath={.status.modelAccess.apiKeySecret}"))
			keySecret = strings.TrimSpace(out)
			g.Expect(keySecret).NotTo(BeEmpty())
		}, 3*time.Minute, 3*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		if CurrentSpecReport().Failed() {
			job, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "job/terminus", "--tail=80"))
			_, _ = fmt.Fprintf(GinkgoWriter, "runner:\n%s\n", job)
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenant, "--ignore-not-found"))
	})

	It("solves a task with the gateway as its model, and the spend lands on the run's key", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: batch/v1
kind: Job
metadata: {name: terminus, namespace: %[1]s}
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
        args: ["-p", "/tasks/greeting", "-a", "terminus-2", "-m", "openai/mockllm", "-n", "1",
               "--base-url", "http://agentidp-gateway.agentidp-system.svc.cluster.local/llm/v1"]
        env:
        - {name: AGENTIDP_SANDBOX_URL, value: "http://evals-sandbox-server.%[1]s.svc.cluster.local"}
        - {name: AGENTIDP_SANDBOX_TOKEN_FILE, value: /var/run/agentidp/token}
        - {name: OPENAI_API_KEY, valueFrom: {secretKeyRef: {name: %[3]s, key: api-key}}}
        volumeMounts:
        - {name: token, mountPath: /var/run/agentidp}
        - {name: task, mountPath: /tasks/greeting}
      volumes:
      - {name: token, projected: {sources: [{serviceAccountToken: {audience: agentidp-sandbox, expirationSeconds: 3600, path: token}}]}}
      - name: task
        configMap:
          name: greeting
          items:
          - {key: task.toml, path: task.toml}
          - {key: instruction.md, path: instruction.md}
          - {key: test.sh, path: tests/test.sh, mode: 0755}
`, ns, e2eImage("harbor-runner"), keySecret))
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "job/terminus", "--for=condition=Complete", "--timeout=1200s"))
		Expect(err).NotTo(HaveOccurred())
		msg, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "job-name=terminus", "-o",
			"jsonpath={.items[0].status.containerStatuses[0].state.terminated.message}"))
		Expect(err).NotTo(HaveOccurred())
		var summary struct {
			Trials, Errors int
			MeanReward     *float64
		}
		Expect(json.Unmarshal([]byte(msg), &summary)).To(Succeed(), msg)
		Expect(summary.Errors).To(BeZero(), msg)
		Expect(summary.MeanReward).NotTo(BeNil(), msg)
		Expect(*summary.MeanReward).To(Equal(1.0), "Terminus typed the model's command into the sandbox: "+msg)

		raw, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "secret", keySecret, "-o", "jsonpath={.data.api-key}"))
		Expect(err).NotTo(HaveOccurred())
		key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
		Expect(err).NotTo(HaveOccurred())
		raw, err = utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "get", "secret", "litellm-master-key", "-o", "jsonpath={.data.key}"))
		Expect(err).NotTo(HaveOccurred())
		master, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", probe, "--", "curl", "-sS", "-m", "30",
				"http://litellm.agentidp-system.svc.cluster.local:4000/key/info?key="+string(key), "-H", "Authorization: Bearer "+string(master)))
			g.Expect(err).NotTo(HaveOccurred())
			var info struct {
				Info struct{ Spend float64 }
			}
			g.Expect(json.Unmarshal([]byte(out), &info)).To(Succeed(), out)
			g.Expect(info.Info.Spend).To(BeNumerically(">", 0), "the run's model calls are spend on its key: %s", out)
		}, 3*time.Minute, 10*time.Second).Should(Succeed())
	})
})
