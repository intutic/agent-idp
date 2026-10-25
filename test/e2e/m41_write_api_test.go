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
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M41: the platform API's conversations. A ServiceAccount token for the gateway's audience is
// accepted by the API too: with it, an editor opens a conversation with a sandboxed agent, sends
// a turn and reads its stream, reads and cancels a task, reads the conversation's usage and ends
// it — every turn through the gateway as that caller. A viewer may not open one, and another
// caller may neither end it nor send to it.
var _ = Describe("M41: platform write API (conversations as the caller: create, stream a turn, get and cancel a task, usage, end)", Ordered, func() {
	const (
		ns       = "e2e-m41"
		apiURL   = "https://agentidp-api.agentidp-system.svc.cluster.local:8091"
		curlPod  = "e2e-m41-curl"
		editorSA = "m41-editor"
		viewerSA = "m41-viewer"
	)
	tokens := map[string]string{}
	// api calls the API from inside the cluster and answers the status and body.
	api := func(token, method, path, body string) (int, string) {
		script := fmt.Sprintf(`curl -sS -k -N -m 240 -o /tmp/out -w '%%{http_code}' -X %s -H 'Authorization: Bearer %s' -H 'Content-Type: application/json' %s%s`,
			method, token, apiURL, path)
		if body != "" {
			script += " -d '" + body + "'"
		}
		out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPod, "--", "sh", "-c", script+"; echo; cat /tmp/out"))
		Expect(err).NotTo(HaveOccurred(), out)
		lines := strings.SplitN(strings.TrimSpace(out), "\n", 2)
		var status int
		_, _ = fmt.Sscanf(lines[0], "%d", &status)
		if len(lines) == 1 {
			return status, ""
		}
		return status, lines[1]
	}
	events := func(stream string) []map[string]any {
		var out []map[string]any
		for _, line := range strings.Split(stream, "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				var ev map[string]any
				Expect(json.Unmarshal([]byte(data), &ev)).To(Succeed(), data)
				out = append(out, ev)
			}
		}
		return out
	}
	var session string

	BeforeAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+ns, "--timeout=240s"))
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", ns))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(ns, "")
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m41-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: default-guardrails, namespace: %[1]s}
spec: {dlp: {pii: false, secrets: true, action: redact}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: helper, namespace: %[1]s}
spec:
  harness: {type: Custom, image: %[2]s}
  sandbox: {enabled: true, scope: session, ttlSeconds: 600}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m41-key}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: %[3]s, namespace: %[1]s}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: %[4]s, namespace: %[1]s}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: m41-editor, namespace: %[1]s}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: agentidp-editor}
subjects: [{kind: ServiceAccount, name: %[3]s, namespace: %[1]s}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: m41-viewer, namespace: %[1]s}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: agentidp-viewer}
subjects: [{kind: ServiceAccount, name: %[4]s, namespace: %[1]s}]
---
apiVersion: v1
kind: Pod
metadata: {name: %[5]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]}
`, ns, e2eImage("harness-chat"), editorSA, viewerSA, curlPod))
		_, err = utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+curlPod, "--timeout=120s"))
		Expect(err).NotTo(HaveOccurred())
		for _, sa := range []string{editorSA, viewerSA} {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "create", "token", sa, "--audience", "agentidp-gateway", "--duration=1h"))
			Expect(err).NotTo(HaveOccurred())
			tokens[sa] = strings.TrimSpace(out)
		}
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", ns, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			op, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deployment/agentidp-controller-manager", "-c", "manager", "--tail=40"))
			router, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deploy/agentidp-gateway-extproc", "--tail=40"))
			_, _ = fmt.Fprintf(GinkgoWriter, "operator:\n%s\nrouter:\n%s\n", op, router)
		}
	})

	It("opens a conversation for an editor, not for a viewer", func() {
		status, body := api(tokens[viewerSA], "POST", "/api/v1/sessions", `{"namespace":"`+ns+`","agent":"helper"}`)
		Expect(status).To(Equal(403), body)
		status, body = api(tokens[editorSA], "POST", "/api/v1/sessions", `{"namespace":"`+ns+`","agent":"helper","contextId":"m41-c1"}`)
		Expect(status).To(Equal(201), body)
		var s map[string]any
		Expect(json.Unmarshal([]byte(body), &s)).To(Succeed())
		session, _ = s["name"].(string)
		Expect(session).NotTo(BeEmpty())
		caller, err := utils.Run(exec.Command("kubectl", "-n", ns, "get", "agentsession", session, "-o", "jsonpath={.spec.caller.subject}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(caller).To(Equal("system:serviceaccount:" + ns + ":" + editorSA))
	})

	It("streams a turn through the gateway, and reads its task", func() {
		var stream []map[string]any
		Eventually(func(g Gomega) {
			status, body := api(tokens[editorSA], "POST", "/api/v1/sessions/"+ns+"/"+session+"/messages", `{"text":"hello through the API"}`)
			g.Expect(status).To(Equal(200), body)
			stream = events(body)
			g.Expect(stream).NotTo(BeEmpty(), body)
			g.Expect(stream[len(stream)-1]["state"]).To(Equal("completed"), body)
		}, 5*time.Minute, 10*time.Second).Should(Succeed())
		var answer strings.Builder
		for _, ev := range stream {
			if ev["kind"] == "artifact" || ev["kind"] == "text" {
				answer.WriteString(fmt.Sprint(ev["text"]))
			}
		}
		Expect(answer.String()).To(ContainSubstring("mockllm-echo: hello through the API"))
		taskID := fmt.Sprint(stream[0]["taskId"])
		Expect(taskID).To(HavePrefix("agentidp:"))
		status, body := api(tokens[editorSA], "GET", "/api/v1/sessions/"+ns+"/"+session+"/tasks/"+taskID, "")
		Expect(status).To(Equal(200), body)
		Expect(body).To(ContainSubstring(`"state":"completed"`))
	})

	It("cancels a running task, and the turn's stream ends with it", func() {
		// The turn streams into a file in the curl pod while this spec cancels it.
		start := fmt.Sprintf(`nohup curl -sS -k -N -m 240 -X POST -H 'Authorization: Bearer %s' -H 'Content-Type: application/json' `+
			`-d '{"text":"hold on mockllm-slow-120"}' -o /tmp/stream %s/api/v1/sessions/%s/%s/messages >/dev/null 2>&1 &`,
			tokens[editorSA], apiURL, ns, session)
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPod, "--", "sh", "-c", "rm -f /tmp/stream; "+start))
		Expect(err).NotTo(HaveOccurred())
		stream := func() []map[string]any {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPod, "--", "cat", "/tmp/stream"))
			return events(out)
		}
		var taskID string
		Eventually(func(g Gomega) {
			evs := stream()
			g.Expect(evs).NotTo(BeEmpty())
			taskID = fmt.Sprint(evs[0]["taskId"])
			g.Expect(taskID).To(HavePrefix("agentidp:"))
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
		status, body := api(tokens[editorSA], "POST", "/api/v1/sessions/"+ns+"/"+session+"/tasks/"+taskID+"/cancel", "")
		Expect(status).To(Equal(200), body)
		Eventually(func(g Gomega) {
			evs := stream()
			g.Expect(evs).NotTo(BeEmpty())
			last := evs[len(evs)-1]
			g.Expect(last["state"]).To(Equal("canceled"))
			g.Expect(last["final"]).To(BeTrue())
		}, 60*time.Second, 3*time.Second).Should(Succeed())
	})

	It("reports the conversation's usage and ends it for its owner only", func() {
		status, body := api(tokens[editorSA], "GET", "/api/v1/sessions/"+ns+"/"+session+"/usage", "")
		Expect(status).To(Equal(200), body)
		Expect(body).To(ContainSubstring(`"model":"mockllm"`))
		status, body = api(tokens[viewerSA], "POST", "/api/v1/sessions/"+ns+"/"+session+"/end", "")
		Expect(status).To(Equal(403), body)
		status, body = api(tokens[editorSA], "POST", "/api/v1/sessions/"+ns+"/"+session+"/end", "")
		Expect(status).To(Equal(200), body)
		Eventually(func() string {
			out, _ := utils.Run(exec.Command("kubectl", "-n", ns, "get", "agentsession", session, "-o", "jsonpath={.status.endedAt}"))
			return out
		}, 60*time.Second, 3*time.Second).ShouldNot(BeEmpty())
		status, _ = api(tokens[editorSA], "POST", "/api/v1/sessions/"+ns+"/"+session+"/messages", `{"text":"again"}`)
		Expect(status).To(Equal(409))
	})
})
