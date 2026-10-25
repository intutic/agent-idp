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

// M46: A2A push notifications, delivered by the gateway (the sandbox has no route out). A task
// sent without waiting gets a callback (tasks/pushNotificationConfig/set, or inline on the send),
// and the receiver — a pod on the cluster's network, which dev-values allows — gets the task's
// events with its token, through to the end. A sandboxed agent's card says so; a callback on an
// address the platform does not call is refused. Both a session-scoped and an agent-scoped agent:
// both go through the session router.
var _ = Describe("M46: push notifications (the gateway delivers a task's events to its callback, set or inline, for session- and agent-scoped agents)", Ordered, func() {
	const (
		ns              = "e2e-m46"
		recvNS          = "e2e-m46-recv"
		gatewayEndpoint = "http://agentidp-gateway.agentidp-system.svc.cluster.local"
	)
	var receiver string
	post := func(agent, body string) string {
		status, reply := gatewayRPC(gatewayEndpoint, ns, agent, body, false)
		Expect(status).To(Equal(200), reply)
		return reply
	}
	start := func(agent, text, extra string) string {
		var id string
		Eventually(func(g Gomega) {
			status, reply := gatewayRPC(gatewayEndpoint, ns, agent, fmt.Sprintf(`{"jsonrpc":"2.0","id":"s","method":"message/send","params":{"configuration":{"blocking":false%s},`+
				`"message":{"kind":"message","role":"user","messageId":"m-%d","contextId":"m46-%s-%d","parts":[{"kind":"text","text":"%s"}]}}}`,
				extra, time.Now().UnixNano(), agent, time.Now().UnixNano(), text), false)
			g.Expect(status).To(Equal(200), reply)
			var v struct {
				Result struct{ ID string } `json:"result"`
			}
			g.Expect(json.Unmarshal([]byte(reply), &v)).To(Succeed(), reply)
			g.Expect(v.Result.ID).NotTo(BeEmpty(), reply)
			id = v.Result.ID
		}, 5*time.Minute, 5*time.Second).Should(Succeed())
		return id
	}
	// pushed answers the events the receiver got on path.
	pushed := func(path string) []map[string]any {
		out, err := utils.Run(exec.Command("kubectl", "-n", recvNS, "exec", "caller", "--", "curl", "-sS", "-m", "10", "http://"+receiver+"/debug/push"))
		Expect(err).NotTo(HaveOccurred())
		var doc struct {
			Pushed []map[string]any `json:"pushed"`
		}
		Expect(json.Unmarshal([]byte(out), &doc)).To(Succeed(), out)
		var got []map[string]any
		for _, p := range doc.Pushed {
			if p["path"] == path {
				got = append(got, p)
			}
		}
		return got
	}
	ended := func(path string) func(g Gomega) {
		return func(g Gomega) {
			got := pushed(path)
			g.Expect(got).NotTo(BeEmpty())
			last, _ := json.Marshal(got[len(got)-1]["event"])
			g.Expect(string(last)).To(ContainSubstring(`"state":"completed"`))
		}
	}

	BeforeAll(func() {
		for _, n := range []string{ns, recvNS} {
			_, _ = utils.Run(exec.Command("kubectl", "wait", "--for=delete", "ns/"+n, "--timeout=240s"))
			_, err := utils.Run(exec.Command("kubectl", "create", "ns", n))
			Expect(err).NotTo(HaveOccurred())
		}
		onboardNamespaceForKagent(ns, "")
		// dev-values opens the gateway's push egress to namespaces with this label.
		_, err := utils.Run(exec.Command("kubectl", "label", "ns", recvNS, "platform.agentidp.io/push-receivers=true", "--overwrite"))
		Expect(err).NotTo(HaveOccurred())
		chat := e2eImage("harness-chat")
		applyManifestM15(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: m46-key, namespace: %[1]s}
stringData: {api-key: sk-dummy}
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: default-guardrails, namespace: %[1]s}
spec: {dlp: {pii: false, secrets: true, action: redact}}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: per-session, namespace: %[1]s}
spec:
  harness: {type: Custom, image: %[3]s}
  sandbox: {enabled: true, scope: session, ttlSeconds: 600}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m46-key}
---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: per-agent, namespace: %[1]s}
spec:
  harness: {type: Custom, image: %[3]s}
  sandbox: {enabled: true}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: m46-key}
---
apiVersion: v1
kind: Pod
metadata: {name: %[4]s, namespace: %[1]s, labels: {platform.agentidp.io/e2e-probe: "true"}}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]}
---
apiVersion: v1
kind: Pod
metadata: {name: receiver, namespace: %[2]s}
spec:
  containers:
  - {name: mockllm, image: "%[5]s", ports: [{containerPort: 8000}]}
---
apiVersion: v1
kind: Pod
metadata: {name: caller, namespace: %[2]s}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]}
`, ns, recvNS, chat, curlPodNameM15, e2eImage("mockllm")))
		for _, p := range []string{ns + "/" + curlPodNameM15, recvNS + "/receiver", recvNS + "/caller"} {
			n, pod, _ := strings.Cut(p, "/")
			_, err := utils.Run(exec.Command("kubectl", "-n", n, "wait", "--for=condition=Ready", "pod/"+pod, "--timeout=180s"))
			Expect(err).NotTo(HaveOccurred())
		}
		ip, err := utils.Run(exec.Command("kubectl", "-n", recvNS, "get", "pod", "receiver", "-o", "jsonpath={.status.podIP}"))
		Expect(err).NotTo(HaveOccurred())
		receiver = strings.TrimSpace(ip) + ":8000"
	})

	AfterAll(func() {
		for _, n := range []string{ns, recvNS} {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", n, "--ignore-not-found", "--wait=false"))
		}
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			router, _ := utils.Run(exec.Command("kubectl", "-n", "agentidp-system", "logs", "deploy/agentidp-gateway-extproc", "--tail=60"))
			_, _ = fmt.Fprintf(GinkgoWriter, "router:\n%s\n", router)
		}
	})

	for i, agent := range []string{"per-session", "per-agent"} {
		It(agent+": a callback set on a running task gets its events, with its token, through to the end", func() {
			id := start(agent, fmt.Sprintf("notify me mockllm-slow-%d", 40+i), "")
			set := post(agent, fmt.Sprintf(`{"jsonrpc":"2.0","id":"p","method":"tasks/pushNotificationConfig/set","params":{"taskId":"%s",`+
				`"pushNotificationConfig":{"id":"c1","url":"http://%s/push/%s","token":"tok-%s"}}}`, id, receiver, agent, agent))
			Expect(set).To(ContainSubstring(`"url":"http://` + receiver + `/push/` + agent + `"`))
			list := post(agent, fmt.Sprintf(`{"jsonrpc":"2.0","id":"l","method":"tasks/pushNotificationConfig/list","params":{"id":"%s"}}`, id))
			Expect(list).To(ContainSubstring(`"id":"c1"`), "the task: %s", post(agent, fmt.Sprintf(`{"jsonrpc":"2.0","id":"g","method":"tasks/get","params":{"id":"%s"}}`, id)))
			Eventually(ended("/push/"+agent), 3*time.Minute, 5*time.Second).Should(Succeed())
			got := pushed("/push/" + agent)
			Expect(got[0]["token"]).To(Equal("tok-" + agent))
			first, _ := json.Marshal(got[0]["event"])
			Expect(string(first)).To(ContainSubstring(id), "the events name the task as its caller knows it")
		})
	}

	It("delivers a callback a send carries, and refuses one on an address the platform does not call", func() {
		start("per-session", "inline please", fmt.Sprintf(`,"pushNotificationConfig":{"url":"http://%s/push/inline","token":"tok-inline"}`, receiver))
		Eventually(ended("/push/inline"), 3*time.Minute, 5*time.Second).Should(Succeed())

		id := start("per-session", "hold mockllm-slow-30", "")
		refused := post("per-session", fmt.Sprintf(`{"jsonrpc":"2.0","id":"p","method":"tasks/pushNotificationConfig/set","params":{"taskId":"%s",`+
			`"pushNotificationConfig":{"url":"http://192.168.10.10/hook"}}}`, id))
		Expect(refused).To(ContainSubstring("does not call"))
	})

	It("says on the agent's card that it takes push notifications", func() {
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", ns, "exec", curlPodNameM15, "--", "curl", "-sS", "-m", "10",
				gatewayEndpoint+"/a2a/"+ns+"/per-agent/.well-known/agent-card.json"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(ContainSubstring(`"pushNotifications":true`))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())
	})
})
