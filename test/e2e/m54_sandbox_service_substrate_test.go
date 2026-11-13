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
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// pushToKindRegistry tags a host image into kind-registry and answers its digest-pinned reference
// there, which atelet pulls (Agent Substrate runs only pinned images).
// On a cloud lane (E2E_IMAGE_REGISTRY set) it copies the image into that registry instead.
func pushToKindRegistry(image, name string) string {
	GinkgoHelper()
	if registry := os.Getenv("E2E_IMAGE_REGISTRY"); registry != "" {
		ref := registry + "/" + name
		_, err := utils.Run(exec.Command("docker", "buildx", "imagetools", "create", "-t", ref, image))
		Expect(err).NotTo(HaveOccurred())
		digest, err := utils.Run(exec.Command("docker", "buildx", "imagetools", "inspect", ref, "--format", "{{.Manifest.Digest}}"))
		Expect(err).NotTo(HaveOccurred())
		repo := ref[:strings.LastIndex(ref, ":")] // name always carries a tag
		return repo + "@" + strings.TrimSpace(digest)
	}
	ref := "localhost:5001/" + name
	for _, args := range [][]string{{"pull", "-q", image}, {"tag", image, ref}, {"push", "-q", ref}} {
		_, err := utils.Run(exec.Command("docker", args...))
		Expect(err).NotTo(HaveOccurred())
	}
	repo, tag, _ := strings.Cut(name, ":")
	out, err := utils.Run(exec.Command("curl", "-fsSI", "-H",
		"Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json",
		"http://localhost:5001/v2/"+repo+"/manifests/"+tag))
	Expect(err).NotTo(HaveOccurred())
	for line := range strings.SplitSeq(out, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "docker-content-digest") {
			return "localhost:5001/" + repo + "@" + strings.TrimSpace(v)
		}
	}
	Fail("no digest for " + ref + ":\n" + out)
	return ""
}

// M54: a SandboxService on a substrate SandboxClass keeps each sandbox as an Agent Substrate actor in
// the class's pool. TrueForge's contract works as on M44's gVisor pods (exec, upload); an idle
// sandbox is suspended with its files and its processes kept, and the next command resumes it; its
// running seconds are billed; deleting the service deletes its actors before the service goes.
var _ = Describe("M54: sandbox service on a substrate SandboxClass (sandboxes as Agent Substrate actors)", Ordered, func() {
	const (
		ns    = "e2e-m54"
		probe = "e2e-m54-curl"
		class = "substrate-gvisor"
		id    = "acme.6a1f3c2e-9b8d-4e7f-a6c5-b4d3e2f1a0b9"
	)
	url := "http://tf-sandbox-server." + ns + ".svc.cluster.local"
	call := func(g Gomega, path, body, contentType string) (int, map[string]any) {
		cmd := fmt.Sprintf(`curl -sS -m 200 -o /tmp/out -w '%%{http_code}' -X POST '%s%s' -H 'Content-Type: %s' --data-binary @- && echo && cat /tmp/out`,
			url, path, contentType)
		c := exec.Command("kubectl", "-n", ns, "exec", "-i", probe, "--", "sh", "-c", cmd)
		c.Stdin = strings.NewReader(body)
		out, err := utils.Run(c)
		g.Expect(err).NotTo(HaveOccurred(), out)
		status, rest, _ := strings.Cut(strings.TrimSpace(out), "\n")
		var v map[string]any
		_ = json.Unmarshal([]byte(rest), &v)
		code, _ := strconv.Atoi(status)
		return code, v
	}
	run := func(command string) string {
		GinkgoHelper()
		raw, _ := json.Marshal(map[string]any{"sandbox_id": id, "command": command})
		var out string
		Eventually(func(g Gomega) {
			code, v := call(g, "/exec", string(raw), "application/json")
			g.Expect(code).To(Equal(200), "%v", v)
			resp, _ := v["response"].(map[string]any)
			g.Expect(resp["exitCode"]).To(BeEquivalentTo(0), "%v", v)
			out, _ = resp["result"].(string)
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		return out
	}
	counter := func() int {
		GinkgoHelper()
		n, err := strconv.Atoi(strings.TrimSpace(run("cat counter")))
		Expect(err).NotTo(HaveOccurred())
		return n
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
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: tf, namespace: %[1]s}
spec:
  flavor: TrueForge
  trueForge: {tenantName: acme}
  callers: [%[1]s]
  className: %[2]s
  image: %[3]q
  idleTTLSeconds: 400
  maxSandboxes: 2
  tenantRef: e2e-m54
---
apiVersion: v1
kind: Pod
metadata: {name: %[4]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"]}
`, ns, class, image, probe))
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+probe, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "sandboxservice/tf", "--for=condition=Ready", "--timeout=600s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			objs, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxservices,workerpools,pods,networkpolicies", "-o", "wide"))
			ss, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxservice", "tf", "-o", "yaml"))
			logs, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "deploy/tf-sandbox-server", "--tail=60"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nservice:\n%s\nserver logs:\n%s\n", objs, ss, logs)
		}
	})

	It("runs commands and uploads in an actor", func() {
		Expect(run("pwd; echo kept > kept.txt; (sh -c 'i=0; while true; do i=$((i+1)); echo $i > counter; sleep 1; done' >/dev/null 2>&1 &); echo started")).
			To(And(ContainSubstring("/workspace"), ContainSubstring("started")))
		Eventually(func(g Gomega) {
			code, v := call(g, "/files/upload?sandbox_id="+id+"&path=up.txt", "uploaded", "application/octet-stream")
			g.Expect(code).To(Equal(200), "%v", v)
		}, time.Minute, 5*time.Second).Should(Succeed())
		Expect(run("cat up.txt kept.txt")).To(And(ContainSubstring("uploaded"), ContainSubstring("kept")))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxservice", "tf", "-o", "jsonpath={.status.activeSandboxes}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("1"))
		}, 2*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("suspends an idle sandbox with its files and processes, and the next command resumes it", func() {
		// idleTTLSeconds 400: suspended after 100s idle, at the next minute's reap. A suspended
		// actor's counter stops, so it falls behind the clock; a running one keeps up.
		before, start := counter(), time.Now()
		time.Sleep(200 * time.Second)
		after, elapsed := counter(), time.Since(start).Seconds()
		Expect(after).To(BeNumerically(">", before), "the background process must survive the suspend")
		Expect(float64(after-before)).To(BeNumerically("<", elapsed-40), "the counter kept up with the clock: the actor was never suspended")
		Expect(run("cat kept.txt up.txt")).To(And(ContainSubstring("kept"), ContainSubstring("uploaded")))
	})

	It("bills the sandbox's running seconds to the service's tenant", func() {
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deployment/usage-postgres", "--", "psql", "-U", "usage", "-d", "usage",
				"-Atc", "SELECT tenant, sum(value) FROM usage_events WHERE agent = 'ss-"+ns+"-tf' AND meter = 'sandbox_seconds' GROUP BY tenant"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(MatchRegexp(`^e2e-m54\|[1-9][0-9]*`))
		}, 3*time.Minute, 10*time.Second).Should(Succeed())
	})

	// Opt-in (E2E_LONG_EXEC=1): the longest command the contract allows runs through the relay and
	// Substrate's router, whose requestTimeout bounds only resolving the actor.
	It("[long] runs a command for most of an hour through the relay", func() {
		if os.Getenv("E2E_LONG_EXEC") == "" {
			Skip("set E2E_LONG_EXEC=1 to run a 59-minute command")
		}
		raw, _ := json.Marshal(map[string]any{"sandbox_id": id, "command": "sleep 3540 && echo done-after-59m", "timeout": 3600})
		cmd := fmt.Sprintf(`curl -sS -m 3700 -X POST '%s/exec' -H 'Content-Type: application/json' --data-binary @-`, url)
		c := exec.Command("kubectl", "-n", ns, "exec", "-i", probe, "--", "sh", "-c", cmd)
		c.Stdin = strings.NewReader(string(raw))
		out, err := utils.Run(c)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring("done-after-59m"))
	})

	It("deletes its actors before the service goes", func() {
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "delete", "sandboxservice", "tf", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())
	})
})
