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

// m65PuterChat runs in Puter's pod: it signs in as the user on stdin and calls Puter's chat driver,
// the call puter.js's puter.ai.chat makes, printing Puter's answer.
const m65PuterChat = `
const http = require('node:http');
const call = (host, path, body, token) => new Promise((resolve, reject) => {
  const data = JSON.stringify(body);
  const req = http.request({host: '127.0.0.1', port: 4100, path, method: 'POST', headers: {
    Host: host, 'Content-Type': 'application/json', 'Content-Length': Buffer.byteLength(data),
    ...(token ? {Authorization: 'Bearer ' + token} : {})}}, (res) => {
    let out = ''; res.on('data', (c) => { out += c; });
    res.on('end', () => res.statusCode >= 300 ? reject(new Error(path + ': ' + res.statusCode + ' ' + out)) : resolve(JSON.parse(out)));
  });
  req.on('error', reject); req.end(data);
});
let input = '';
process.stdin.on('data', (c) => { input += c; }).on('end', async () => {
  try {
    const {password, domain, model, prompt} = JSON.parse(input);
    const {token} = await call(domain, '/login', {username: 'admin', password});
    const out = await call('api.' + domain, '/drivers/call', {interface: 'puter-chat-completion', driver: 'ai-chat',
      method: 'complete', args: {model, messages: [{role: 'user', content: prompt}]}}, token);
    process.stdout.write(JSON.stringify(out));
  } catch (e) { console.error(e.message); process.exit(1); }
});`

// M65: Puter beside the platform (hack/puter, docs/guides/puter.md). Puter's AI is the platform's
// models: a chat through Puter's own API reaches mockllm, and its spend lands on the virtual key
// of Puter's model-client agent. And Puter's files are a tool for agents: an agent's model asks
// puter-mcp to write a file, which Puter's API then serves, and a path outside the agents' folder
// is refused, by puter-mcp and by Puter's own check on the token. Nightly, and skipped where Puter
// is not installed (bootstrap's WITH_PUTER=1).
var _ = Describe("M65: Puter [nightly] (Puter's AI on the platform's models, its files a tool for agents)", Ordered, func() {
	const (
		puterNS = "puter"
		ns      = "e2e-m65"
		agent   = "m65-files"
		folder  = "Agents/e2e-m65"
	)
	var domain, password string

	// curlFromProbe runs curl in the probe pod with its URL and headers in a curl config on stdin, so
	// no key or token is on a command line, which utils.Run logs.
	curlFromProbe := func(method, url string, headers []string, body string) (string, error) {
		q := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace
		cfg := fmt.Sprintf("url = \"%s\"\nrequest = \"%s\"\n", q(url), method)
		for _, h := range headers {
			cfg += fmt.Sprintf("header = \"%s\"\n", q(h))
		}
		if body != "" {
			cfg += fmt.Sprintf("header = \"Content-Type: application/json\"\ndata = \"%s\"\n", q(body))
		}
		cmd := exec.Command("kubectl", "-n", ns, "exec", "-i", curlPodNameM15, "--", "curl", "-sS", "-m", "30", "-w", "\n%{http_code}", "-K", "-")
		cmd.Stdin = strings.NewReader(cfg)
		return utils.Run(cmd)
	}
	puterAPI := func(method, path, token string, body string) (string, error) {
		return curlFromProbe(method, "http://puter."+puterNS+".svc.cluster.local:4100"+path,
			[]string{"Host: api." + domain, "Authorization: Bearer " + token}, body)
	}
	secretValue := func(namespace, name, key string) string {
		raw, err := utils.Run(exec.Command("kubectl", "-n", namespace, "get", "secret", name, "-o", "jsonpath={.data."+key+"}"))
		Expect(err).NotTo(HaveOccurred())
		b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
		Expect(err).NotTo(HaveOccurred())
		return string(b)
	}

	BeforeAll(func() {
		if _, err := utils.Run(exec.Command("kubectl", "-n", puterNS, "get", "deployment", "puter")); err != nil {
			Skip("Puter is not installed (bootstrap with WITH_PUTER=1, or hack/puter/install.sh)")
		}
		cfg := secretValue(puterNS, "puter-config", `config\.json`)
		var c struct{ Domain string }
		Expect(json.Unmarshal([]byte(cfg), &c)).To(Succeed())
		domain = c.Domain
		logs, err := utils.Run(exec.Command("kubectl", "-n", puterNS, "logs", "deploy/puter"))
		Expect(err).NotTo(HaveOccurred())
		for line := range strings.Lines(logs) {
			if _, p, ok := strings.Cut(line, "password for admin is: "); ok {
				password = strings.TrimSpace(p)
			}
		}
		if password == "" {
			Skip("Puter's admin has changed the first password: M65 signs in with it")
		}

		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err = utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m65-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: default-guardrails, namespace: %[1]s}
spec: {dlp: {pii: false, secrets: true, action: redact}}
---
apiVersion: v1
kind: Pod
metadata: {name: %[2]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]}
`, ns, curlPodNameM15))
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+curlPodNameM15, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		By("giving the namespace's agents a Puter folder (hack/puter/agent-files.sh)")
		_, err = utils.Run(exec.Command("hack/puter/agent-files.sh", ns, folder))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagents,toolbindings,pods", "-o", "wide"))
			conds, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "managedagent", agent, "-o",
				`jsonpath={range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}`))
			out += "\n" + conds
			logs, _ := utils.Run(exec.Command("kubectl", "-n", ns, "logs", "deploy/puter-files", "--tail=40"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\nputer-mcp:\n%s\n", out, logs)
		}
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
	})

	It("answers a chat through Puter from the platform's models, on Puter's own budgeted key", func() {
		model, err := utils.Run(exec.Command("kubectl", "-n", puterNS, "get", "managedagent", "puter", "-o", "jsonpath={.status.modelAccess.model}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(model)).NotTo(BeEmpty(), "Puter's agent has its model key")
		in, err := json.Marshal(map[string]string{"password": password, "domain": domain,
			"model": "ollama:ollama/" + strings.TrimSpace(model), "prompt": "hello from puter"})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "-n", puterNS, "exec", "-i", "deploy/puter", "-c", "puter", "--", "node", "-e", m65PuterChat)
			cmd.Stdin = strings.NewReader(string(in))
			out, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring("mockllm-echo: hello from puter"), "Puter's chat reached mockllm through the adapter and the gateway")
		}, 3*time.Minute, 10*time.Second).Should(Succeed())

		keySecret, err := utils.Run(exec.Command("kubectl", "-n", puterNS, "get", "managedagent", "puter", "-o", "jsonpath={.status.modelAccess.apiKeySecret}"))
		Expect(err).NotTo(HaveOccurred())
		key := secretValue(puterNS, strings.TrimSpace(keySecret), "api-key")
		master := secretValue("agentidp-system", "litellm-master-key", "key")
		Eventually(func(g Gomega) {
			out, err := curlFromProbe("GET", "http://litellm.agentidp-system.svc.cluster.local:4000/key/info?key="+key,
				[]string{"Authorization: Bearer " + master}, "")
			g.Expect(err).NotTo(HaveOccurred())
			out = out[:strings.LastIndex(out, "\n")] // the status code curlFromProbe appends
			var info struct {
				Info struct{ Spend float64 }
			}
			g.Expect(json.Unmarshal([]byte(out), &info)).To(Succeed(), out)
			g.Expect(info.Info.Spend).To(BeNumerically(">", 0), "Puter's chats are spend on Puter's key: %s", out)
		}, 3*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("lets an agent write a Puter file through puter-mcp, which Puter serves, and keeps it inside its folder", func() {
		applyManifestM15(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ToolBinding
metadata: {name: %[1]s-binding, namespace: %[2]s}
spec:
  agentRef: %[1]s
  toolRef: {kind: Service, name: puter-files}
  credentialSource: secret
  secretRef: puter-files-mcp
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  harness:
    type: Custom
    image: %[3]s
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m65-key}
  sandbox: {enabled: true}
  tools:
  - name: puter-files
    kind: Service
    url: http://puter-files:8080/mcp
    toolBindingRef: %[1]s-binding
`, agent, ns, e2eImage("harness-chat")))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "toolbinding", agent+"-binding",
				"-o", `jsonpath={.status.conditions[?(@.type=="Bound")].status}/{.status.conditions[?(@.type=="CredentialReady")].status}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True/True"))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
		endpoint := waitForGatewayEndpointM15(ns, agent, m31GatewayEndpoint)
		ask := func(prompt string) string {
			var reply string
			Eventually(func(g Gomega) {
				msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "1", "method": "message/send", "params": map[string]any{
					"message": map[string]any{"role": "user", "messageId": fmt.Sprintf("m-%d", time.Now().UnixNano()),
						"parts": []any{map[string]string{"kind": "text", "text": prompt}}}}})
				g.Expect(err).NotTo(HaveOccurred())
				out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "600",
					"-X", "POST", endpoint, "-H", gatewayAuthHeader(), "-H", "Content-Type: application/json", "-d", string(msg)))
				g.Expect(err).NotTo(HaveOccurred())
				// The model's answer from the tool's result: the agent sandbox rolls onto the template
				// that carries the bound tool after its first start, so early turns may lack it.
				g.Expect(out).To(MatchRegexp(`mockllm-echo: .*(wrote|leaves)`), "model → puter-mcp → model")
				reply = out
			}, 8*time.Minute, 10*time.Second).Should(Succeed())
			return reply
		}

		By("the model asks puter-mcp to write a file in the agents' folder")
		reply := ask(`Save the note. mockllm-call-tool: write_file {"path":"notes/m65.txt","content":"written by an agent"}`)
		Expect(reply).To(ContainSubstring("wrote 19 bytes to notes/m65.txt"))

		By("Puter's own API serves the file the agent wrote")
		token := secretValue(ns, "puter-files-token", "token")
		root := "/admin/" + folder
		out, err := puterAPI("GET", "/fs/read?path="+root+"/notes/m65.txt", token, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(HavePrefix("written by an agent"), out)
		Expect(out).To(HaveSuffix("\n200"), out)

		By("a path that leaves the folder is refused by puter-mcp")
		reply = ask(`Escape. mockllm-call-tool: write_file {"path":"../m65-escape.txt","content":"x"}`)
		Expect(reply).To(ContainSubstring("leaves the agents"))

		By("and by Puter, whose token for puter-mcp holds the folder only")
		out, err = puterAPI("POST", "/fs/mkdir", token, `{"path":"/admin/m65-escape","create_missing_parents":true}`)
		Expect(err).NotTo(HaveOccurred())
		lines := strings.Split(strings.TrimSpace(out), "\n")
		Expect(lines[len(lines)-1]).To(MatchRegexp(`^4\d\d$`), "Puter refuses the folder's token outside it: %s", out)
	})
})
