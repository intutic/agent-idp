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

// sandboxServiceManifest is a SandboxService serving TrueForge tenant "acme" to callers in ns,
// a curl probe there, and one in outsider (not a caller).
func sandboxServiceManifest(ns, outsider, probe, extra string) string {
	return fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: tf, namespace: %[1]s}
spec:
  flavor: TrueForge
  trueForge: {tenantName: acme}
  callers: [%[1]s]
  idleTTLSeconds: 60
  maxSandboxes: 3
  tenantRef: e2e-m44
---
apiVersion: v1
kind: Pod
metadata: {name: %[3]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"]}
---
apiVersion: v1
kind: Pod
metadata: {name: %[3]s, namespace: %[2]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "7200"]}
%[4]s`, ns, outsider, probe, extra)
}

func dumpSandboxService(ns string) {
	objs, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxservices,sandboxclaims,pods,networkpolicies", "-o", "wide"))
	ss, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxservice", "tf", "-o", "yaml"))
	logs, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "deploy/tf-sandbox-server", "--tail=60"))
	_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nservice:\n%s\nserver logs:\n%s\n", objs, ss, logs)
}

// M44: a SandboxService serves TrueForge's sandbox provider contract from gVisor sandboxes. From a
// caller namespace: a command for a new sandbox id starts one and runs (pwd is the workdir, the
// env and cwd reach it, the exit code comes back); an upload lands in the sandbox and reads back
// through exec as TrueForge reads files; a command past its timeout is killed; the sandbox has no
// egress; another tenant's id is refused; a pod outside the callers cannot reach the service at
// all. The sandbox's seconds are billed to the service's tenant, and an idle sandbox is deleted
// after its TTL. M44b (nightly) runs TrueForge's own TFYSandboxProvider against it.
var _ = Describe("M44: sandbox service (TrueForge's sandbox provider contract served from gVisor sandboxes)", Ordered, func() {
	const (
		ns       = "e2e-m44"
		outsider = "e2e-m44-out"
		probe    = "e2e-m44-curl"
		id       = "acme.4f7b5e2a-1c3d-4e5f-8a9b-0c1d2e3f4a5b"
	)
	url := "http://tf-sandbox-server." + ns + ".svc.cluster.local"
	curl := func(g Gomega, from, method, path, body, contentType string) (int, map[string]any) {
		cmd := fmt.Sprintf(`curl -sS -m 200 -o /tmp/out -w '%%{http_code}' -X %s '%s%s' -H 'Content-Type: %s' --data-binary @- && echo && cat /tmp/out`,
			method, url, path, contentType)
		c := exec.Command("kubectl", "-n", from, "exec", "-i", probe, "--", "sh", "-c", cmd)
		c.Stdin = strings.NewReader(body)
		out, err := utils.Run(c)
		g.Expect(err).NotTo(HaveOccurred(), out)
		status, rest, _ := strings.Cut(strings.TrimSpace(out), "\n")
		var v map[string]any
		_ = json.Unmarshal([]byte(rest), &v)
		var code int
		_, _ = fmt.Sscanf(status, "%d", &code)
		return code, v
	}
	run := func(command string, extra map[string]any) (int, map[string]any) {
		req := map[string]any{"sandbox_id": id, "command": command}
		for k, v := range extra {
			req[k] = v
		}
		raw, _ := json.Marshal(req)
		var code int
		var v map[string]any
		Eventually(func(g Gomega) {
			code, v = curl(g, ns, "POST", "/exec", string(raw), "application/json")
			g.Expect(code).NotTo(BeElementOf(0, 503), "%v", v) // a cold sandbox may still be starting
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		return code, v
	}
	result := func(v map[string]any) (int, string) {
		resp, _ := v["response"].(map[string]any)
		code, _ := resp["exitCode"].(float64)
		out, _ := resp["result"].(string)
		return int(code), out
	}

	BeforeAll(func() {
		for _, n := range []string{ns, outsider} {
			_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+n, "--timeout=240s"))
			_, err := utils.Run(exec.Command("kubectl", "create", "ns", n))
			Expect(err).NotTo(HaveOccurred())
		}
		applyManifestM15(sandboxServiceManifest(ns, outsider, probe, ""))
		for _, n := range []string{ns, outsider} {
			_, err := utils.Run(exec.Command("kubectl", "-n", n, "wait", "--for=condition=Ready", "pod/"+probe, "--timeout=120s"))
			Expect(err).NotTo(HaveOccurred())
		}
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "sandboxservice/tf", "--for=condition=Ready", "--timeout=300s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		for _, n := range []string{ns, outsider} {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", n, "--ignore-not-found", "--wait=false"))
		}
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			dumpSandboxService(ns)
		}
	})

	It("reports its address", func() {
		got, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxservice", "tf", "-o", "jsonpath={.status.url}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(url))
	})

	It("starts a gVisor sandbox for a new id and runs commands in it, with their env, cwd and exit code", func() {
		code, v := run(`printf '%s\n' "$(pwd)" "$PATH"`, nil)
		Expect(code).To(Equal(200), "%v", v)
		Expect(v["success"]).To(BeTrue())
		exit, out := result(v)
		Expect(exit).To(Equal(0))
		Expect(out).To(HavePrefix("/workspace\n"))

		_, v = run(`mkdir -p sub && cd sub && echo "$GREETING from $(pwd) as $(id -u)"; exit 3`, map[string]any{"env": map[string]string{"GREETING": "hi"}})
		exit, out = result(v)
		Expect(exit).To(Equal(3))
		Expect(out).To(Equal("hi from /workspace/sub as 65532\n"))
		_, v = run("pwd", map[string]any{"cwd": "sub"})
		_, out = result(v)
		Expect(strings.TrimSpace(out)).To(Equal("/workspace/sub"))

		claim, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxclaims", "-l", "platform.agentidp.io/sandbox-service=tf",
			"-o", "jsonpath={.items[*].metadata.annotations.platform\\.agentidp\\.io/sandbox-id}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(claim).To(Equal(id))
		rc, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "pods", "-l", "platform.agentidp.io/sandbox-service=tf", "-o", "jsonpath={.items[*].spec.runtimeClassName}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(rc).To(Equal("gvisor"))
	})

	It("writes an upload into the sandbox, which reads back as TrueForge reads files", func() {
		var v map[string]any
		var code int
		Eventually(func(g Gomega) {
			code, v = curl(g, ns, "POST", "/files/upload?sandbox_id="+id+"&path=uploads/note.txt", "uploaded by m44", "application/octet-stream")
			g.Expect(code).To(Equal(200), "%v", v)
		}, time.Minute, 5*time.Second).Should(Succeed())
		Expect(v["success"]).To(BeTrue())
		_, v = run(`stat -L --printf='{"size":%s,"type":"%F"}' 'uploads/note.txt'`, nil)
		_, out := result(v)
		Expect(out).To(Equal(`{"size":15,"type":"regular file"}`))
		_, v = run("base64 -w0 'uploads/note.txt'", nil)
		_, out = result(v)
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(decoded)).To(Equal("uploaded by m44"))

		Eventually(func(g Gomega) {
			code, _ = curl(g, ns, "POST", "/files/upload?sandbox_id="+id+"&path=../escape", "x", "application/octet-stream")
			g.Expect(code).To(Equal(400))
		}, time.Minute, 5*time.Second).Should(Succeed())
	})

	It("kills a command past its timeout", func() {
		start := time.Now()
		_, v := run("sleep 60; echo late", map[string]any{"timeout": 3})
		exit, out := result(v)
		Expect(exit).To(Equal(137), "killed (SIGKILL)")
		Expect(out).NotTo(ContainSubstring("late"))
		Expect(time.Since(start)).To(BeNumerically("<", 30*time.Second))
		// The sandbox's own process is `sleep infinity`; the timed-out command's was `sleep 60`.
		_, v = run(`for p in /proc/[0-9]*; do tr '\000' ' ' < "$p/cmdline" 2>/dev/null; echo; done | grep -c '^sleep 60 ' || true`, nil)
		_, out = result(v)
		Expect(strings.TrimSpace(out)).To(Equal("0"), "nothing left running")
	})

	It("gives the sandbox no egress", func() {
		code, v := run(`python3 -c "import urllib.request; urllib.request.urlopen('http://agentidp-gateway.agentidp-system.svc.cluster.local/', timeout=5)" 2>&1; echo exit=$?`, nil)
		_, out := result(v)
		Expect(out).To(ContainSubstring("exit=1"), "HTTP %d: %v", code, v)
	})

	It("refuses another tenant's sandbox, and callers outside its namespaces cannot reach it", func() {
		Eventually(func(g Gomega) {
			code, v := curl(g, ns, "POST", "/exec", `{"sandbox_id":"other.4f7b5e2a-1c3d-4e5f-8a9b-0c1d2e3f4a5b","command":"id"}`, "application/json")
			g.Expect(code).To(Equal(403), "%v", v)
			g.Expect(v["success"]).To(BeFalse())
		}, time.Minute, 5*time.Second).Should(Succeed())
		out, err := utils.Run(exec.Command("kubectl", "-n", outsider, "exec", probe, "--", "sh", "-c",
			fmt.Sprintf(`curl -sS -m 10 -o /dev/null -w '%%{http_code}' -X POST '%s/exec' -d '{}' || echo blocked`, url)))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("blocked"))
	})

	It("bills the sandbox's seconds to the service's tenant", func() {
		Eventually(func(g Gomega) {
			// Kept in use: its idle TTL is as long as the meter's minute, so an idle one can be gone before a tick.
			run("true", nil)
			out, err := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "exec", "deployment/usage-postgres", "--", "psql", "-U", "usage", "-d", "usage",
				"-Atc", "SELECT tenant, sum(value) FROM usage_events WHERE agent = 'ss-"+ns+"-tf' AND meter = 'sandbox_seconds' GROUP BY tenant"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(MatchRegexp(`^e2e-m44\|[1-9][0-9]*`))
		}, 3*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("deletes a sandbox once it has been idle for its TTL", func() {
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxclaims", "-l", "platform.agentidp.io/sandbox-service=tf", "-o", "name"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(BeEmpty())
		}, 5*time.Minute, 10*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			n, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxservice", "tf", "-o", "jsonpath={.status.activeSandboxes}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(n).To(BeElementOf("", "0"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("runs commands through the sandbox's own daemon: its server holds no pods/exec", func() {
		rules, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "role", "tf-sandbox-server", "-o", "jsonpath={.rules[*].resources}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(rules).NotTo(ContainSubstring("pods/exec"))
		can, _ := utils.Run(exec.Command("kubectl", "auth", "can-i", "create", "pods/exec", "-n", ns,
			"--as", "system:serviceaccount:"+ns+":tf-sandbox-server"))
		Expect(strings.TrimSpace(can)).To(Equal("no"))
	})

	It("requires a credential when it has auth, and serves exposed callers through the Gateway", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: ServiceAccount
metadata: {name: caller, namespace: %[1]s}
---
apiVersion: v1
kind: Secret
metadata: {name: tfauth-keys, namespace: %[1]s}
stringData: {forge: m44-api-key-not-real}
---
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: tfauth, namespace: %[1]s}
spec:
  flavor: TrueForge
  trueForge: {tenantName: acme}
  callers: [%[1]s]
  idleTTLSeconds: 60
  expose: true
  auth:
    apiKeySecretRef: tfauth-keys
    serviceAccounts: [{namespace: %[1]s, name: caller}]
`, ns))
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "sandboxservice/tfauth", "--for=condition=Ready", "--timeout=300s"))
		Expect(err).NotTo(HaveOccurred())
		saToken, err := utils.Run(exec.Command("kubectl", "-n", ns, "create", "token", "caller", "--audience", "agentidp-sandbox"))
		Expect(err).NotTo(HaveOccurred())
		external, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxservice", "tfauth", "-o", "jsonpath={.status.externalURL}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(external).To(HaveSuffix("/sandbox/" + ns + "/tfauth/"))
		body := `{"sandbox_id":"acme.5a8c6f3b-2d4e-4f60-9b1c-1d2e3f4a5b6c","command":"echo authed"}`
		status := func(g Gomega, from, url, bearer string) int {
			hdr := ""
			if bearer != "" {
				hdr = "-H 'Authorization: Bearer " + strings.TrimSpace(bearer) + "'"
			}
			out, err := utils.Run(exec.Command("kubectl", "-n", from, "exec", probe, "--", "sh", "-c",
				fmt.Sprintf(`curl -sS -m 200 -o /dev/null -w '%%{http_code}' -X POST '%sexec' -H 'Content-Type: application/json' %s -d '%s'`, url, hdr, body)))
			g.Expect(err).NotTo(HaveOccurred(), out)
			var code int
			_, _ = fmt.Sscanf(strings.TrimSpace(out), "%d", &code)
			return code
		}
		inCluster := "http://tfauth-sandbox-server." + ns + ".svc.cluster.local/"
		Eventually(func(g Gomega) {
			g.Expect(status(g, ns, inCluster, "")).To(Equal(401), "no credential")
			g.Expect(status(g, ns, inCluster, "wrong")).To(Equal(401), "a wrong credential")
			g.Expect(status(g, ns, inCluster, "m44-api-key-not-real")).To(Equal(200), "an API key")
			g.Expect(status(g, ns, inCluster, saToken)).To(Equal(200), "a listed service account's token")
		}, 5*time.Minute, 10*time.Second).Should(Succeed())
		By("through the Gateway, from a namespace that is not a caller")
		Eventually(func(g Gomega) {
			g.Expect(status(g, outsider, external, "")).To(Equal(401))
			g.Expect(status(g, outsider, external, "m44-api-key-not-real")).To(Equal(200))
		}, 3*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("serves Code Mode: a sandbox's requests reach TrueForge's side of the service's NATS, and nothing else", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: SandboxService
metadata: {name: tfcode, namespace: %[1]s}
spec:
  flavor: TrueForge
  trueForge: {tenantName: acme}
  callers: [%[1]s]
  idleTTLSeconds: 120
  image: %[2]s
  codeMode: true
`, ns, natsBoxImage))
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "sandboxservice/tfcode", "--for=condition=Ready", "--timeout=300s"))
		Expect(err).NotTo(HaveOccurred())
		codeURL, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "sandboxservice", "tfcode", "-o", "jsonpath={.status.codeModeURL}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(codeURL).To(Equal("ws://tfcode-nats." + ns + ".svc.cluster.local:4223"))

		By("TrueForge's side: a responder for every session's Code Mode subject, from a caller namespace")
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata: {name: code-mode-responder, namespace: %[1]s}
spec:
  containers:
  - {name: nats, image: %[2]s, command: ["nats", "--server", "%[3]s", "reply", "sandbox.bridge.*.mcp", "{\"ok\":true,\"result\":\"tools for m44\"}"]}
`, ns, natsBoxImage, codeURL))
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/code-mode-responder", "--timeout=180s"))
		Expect(err).NotTo(HaveOccurred())

		codeExec := func(g Gomega, command string) (int, string) {
			body, _ := json.Marshal(map[string]any{"sandbox_id": "acme.7c9d0e1f-2a3b-4c5d-8e6f-7a8b9c0d1e2f", "command": command, "timeout": 30})
			c := exec.Command("kubectl", "-n", ns, "exec", "-i", probe, "--", "sh", "-c",
				`curl -sS -m 200 -X POST http://tfcode-sandbox-server.`+ns+`.svc.cluster.local/exec -H 'Content-Type: application/json' --data-binary @-`)
			c.Stdin = strings.NewReader(string(body))
			out, err := utils.Run(c)
			g.Expect(err).NotTo(HaveOccurred(), out)
			var v map[string]any
			g.Expect(json.Unmarshal([]byte(out), &v)).To(Succeed(), out)
			return result(v)
		}
		By("the sandbox's side: through its relay on localhost:4444, a request gets TrueForge's reply")
		Eventually(func(g Gomega) {
			code, out := codeExec(g, `nats --server ws://localhost:4444 request sandbox.bridge.m44.mcp '{"op":"list_tools","server":"x"}'`)
			g.Expect(code).To(Equal(0), out)
			g.Expect(out).To(ContainSubstring("tools for m44"))
		}, 5*time.Minute, 10*time.Second).Should(Succeed())
		By("and it may not listen to other sessions' subjects")
		Eventually(func(g Gomega) {
			_, out := codeExec(g, `timeout 5 nats --server ws://localhost:4444 sub 'sandbox.bridge.>' 2>&1`)
			g.Expect(out).To(ContainSubstring("Permissions Violation"))
		}, time.Minute, 5*time.Second).Should(Succeed())
		By("a namespace that is not a caller does not reach TrueForge's side")
		out, _ := utils.Run(exec.Command("kubectl", "-n", outsider, "exec", probe, "--", "sh", "-c",
			"curl -sS -m 8 -o /dev/null -w '%{http_code}' http://tfcode-nats."+ns+".svc.cluster.local:4223/ || echo blocked"))
		Expect(out).To(ContainSubstring("blocked"))
	})
})

// natsBoxImage plays both sides of TrueForge's Code Mode in M44: its NATS CLI speaks WebSocket.
const natsBoxImage = "natsio/nats-box:0.18.1"

// M44b: TrueForge's own sandbox client (TFYSandboxProvider from the pinned @truefoundry/
// trueforge-core in harness-trueforge) against a SandboxService: it creates a sandbox, discovers
// its root, uploads and downloads a file, runs a command with env, and its tenant check and ours
// agree.
var _ = Describe("M44b: sandbox service under TrueForge's own client [nightly]", Ordered, func() {
	const (
		ns       = "e2e-m44b"
		outsider = "e2e-m44b-out"
		probe    = "e2e-m44b-curl"
		client   = "e2e-m44b-trueforge"
	)
	script := `
const core = require("/usr/local/lib/node_modules/@truefoundry/trueforge/node_modules/@truefoundry/trueforge-core/dist/core/index.js");
const quiet = { child() { return quiet; }, debug() {}, info() {}, warn() {}, error() {} };
const p = new core.TFYSandboxProvider({ serverUrl: process.argv[1], natsBridgeUrl: "unused", tenantName: "acme",
  fileMaxBytesForDownload: 1 << 20, defaultExecTimeoutMs: 120000, logger: quiet });
(async () => {
  const out = {};
  const { sandboxId } = await p.createSandbox();
  out.id = sandboxId;
  out.pwd = await p.exec({ sandboxId, command: "pwd" });
  await p.uploadFile({ sandboxId, remotePath: "uploads/hello.txt", content: Buffer.from("hello from trueforge") });
  out.download = (await p.downloadFile({ sandboxId, path: "uploads/hello.txt" })).toString();
  out.env = await p.exec({ sandboxId, command: 'echo "$GREETING"; echo "$PATH"', env: { GREETING: "hi" } });
  try { await p.exec({ sandboxId: "other." + sandboxId.split(".")[1], command: "id" }); out.foreign = "ran"; }
  catch (e) { out.foreign = e.name; }
  console.log(JSON.stringify(out));
})().catch(e => { console.log(JSON.stringify({ error: String(e) })); process.exit(1); });
`

	BeforeAll(func() {
		for _, n := range []string{ns, outsider} {
			_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+n, "--timeout=240s"))
			_, err := utils.Run(exec.Command("kubectl", "create", "ns", n))
			Expect(err).NotTo(HaveOccurred())
		}
		applyManifestM15(sandboxServiceManifest(ns, outsider, probe, fmt.Sprintf(`---
apiVersion: v1
kind: Pod
metadata: {name: %s, namespace: %s}
spec:
  restartPolicy: Never
  securityContext: {runAsNonRoot: true, runAsUser: 65532}
  containers:
  - {name: node, image: %q, command: ["sleep", "7200"]}
`, client, ns, e2eImage("harness-trueforge"))))
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+client, "--timeout=300s"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "sandboxservice/tf", "--for=condition=Ready", "--timeout=300s"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		for _, n := range []string{ns, outsider} {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", n, "--ignore-not-found", "--wait=false"))
		}
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			dumpSandboxService(ns)
		}
	})

	It("serves TrueForge's TFYSandboxProvider: create, exec, upload, download, env, and the tenant check", func() {
		var got struct {
			ID  string `json:"id"`
			Pwd struct {
				Success  bool `json:"success"`
				Response struct {
					ExitCode int    `json:"exitCode"`
					Result   string `json:"result"`
				} `json:"response"`
			} `json:"pwd"`
			Download string `json:"download"`
			Env      struct {
				Response struct {
					Result string `json:"result"`
				} `json:"response"`
			} `json:"env"`
			Foreign string `json:"foreign"`
			Error   string `json:"error"`
		}
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", client, "--", "node", "-e", script, "http://tf-sandbox-server."+ns+".svc.cluster.local"))
			g.Expect(err).NotTo(HaveOccurred(), out)
			lines := utils.GetNonEmptyLines(out)
			g.Expect(json.Unmarshal([]byte(lines[len(lines)-1]), &got)).To(Succeed(), out)
			g.Expect(got.Error).To(BeEmpty())
		}, 6*time.Minute, 10*time.Second).Should(Succeed())
		Expect(got.ID).To(HavePrefix("acme."))
		Expect(got.Pwd.Success).To(BeTrue())
		Expect(strings.TrimSpace(got.Pwd.Response.Result)).To(Equal("/workspace"))
		Expect(got.Download).To(Equal("hello from trueforge"))
		Expect(got.Env.Response.Result).To(HavePrefix("hi\n/workspace/mcp-client/bin:"), "TrueForge's PATH, absolutized against the root it discovered")
		Expect(got.Foreign).To(Equal("SandboxTenantMismatchError"))
	})
})
