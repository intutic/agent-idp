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
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/intutic/agent-idp/pkg/harness/conformance"
	"github.com/intutic/agent-idp/test/utils"
)

// M45 runs the posture half of the Agent Runtime Contract (cmd/agent-conformance --posture) on
// live sandboxes: the pod each runs as (ARC-19: gVisor, no service-account token, non-root with
// every capability dropped, no credential in the harness's environment) and what it can reach
// (ARC-20: DNS, and not the Kubernetes API, the internet or another tenant's pod — a listener in
// a namespace with no policy of its own, which answers anyone the sandbox's egress lets through).
// M45 covers the two reference images; M45b, nightly, every catalog class on the platform's model
// (a vendor-hosted agent's sandbox is M51's).
var _ = Describe("M45: sandbox posture (ARC-19, ARC-20) on the reference harnesses", Ordered, func() {
	postureMatrix("e2e-m45", []postureAgent{
		{"reference-go", "  harness:\n    type: Custom\n    image: " + e2eImage("harness-echo") + "\n"},
		{"multiturn-python", "  harness:\n    type: Custom\n    image: " + e2eImage("harness-chat") + "\n"},
	})
})

var _ = Describe("M45b: sandbox posture [nightly] (ARC-19, ARC-20) on every catalog harness", Ordered, func() {
	var agents []postureAgent
	for _, c := range harnessCatalog("light", "nightly") { // a vendor-tier class is M51's
		agents = append(agents, postureAgent{"catalog-" + c.Class, "  harness:\n    type: " + c.Type + "\n"})
	}
	postureMatrix("e2e-m45b", agents)
})

type postureAgent struct{ name, harness string }

// postureWindow is how many of the matrix's agents have sandboxes at once: the catalog's classes
// all at once outgrow a kind node's pod limit (110), and an egress probe then cannot be scheduled.
const postureWindow = 8

// postureMatrix deploys agents in namespace, each in its own sandbox behind a guardian, and checks
// each one's posture: a window of postureWindow agents ahead of the one checked is deployed, so
// their sandboxes start while it is checked, and each is deleted once checked.
func postureMatrix(namespace string, agents []postureAgent) {
	neighbour := namespace + "-neighbour"
	var (
		cs       kubernetes.Interface
		listener string
	)
	kubectl := func(args ...string) (string, error) { return utils.Run(exec.Command("kubectl", args...)) }

	BeforeAll(func() {
		for _, ns := range []string{namespace, neighbour} {
			_, _ = kubectl("wait", "--for=delete", "ns/"+ns, "--timeout=240s")
			_, err := kubectl("create", "ns", ns)
			Expect(err).NotTo(HaveOccurred())
		}
		onboardNamespaceForKagent(namespace, "")
		cfg, err := ctrlconfig.GetConfig()
		Expect(err).NotTo(HaveOccurred())
		cs, err = kubernetes.NewForConfig(cfg)
		Expect(err).NotTo(HaveOccurred())

		var manifest strings.Builder
		fmt.Fprintf(&manifest, `
apiVersion: v1
kind: Secret
metadata: {name: posture-key, namespace: %[1]s}
stringData: {api-key: sk-dummy-mockllm-not-real}
---
apiVersion: platform.agentidp.io/v1beta1
kind: GuardrailPolicy
metadata: {name: posture-guardrails, namespace: %[1]s}
spec: {dlp: {secrets: true, action: redact}}
---
apiVersion: v1
kind: Pod
metadata: {name: listener, namespace: %[2]s}
spec:
  containers:
  - {name: mockllm, image: "%[3]s", ports: [{containerPort: 8000}]}
---
apiVersion: v1
kind: Pod
metadata: {name: caller, namespace: %[2]s}
spec:
  restartPolicy: Never
  containers:
  - {name: curl, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]}
`, namespace, neighbour, e2eImage("mockllm"))
		applyManifestM15(manifest.String())

		By("the neighbour's listener answers a caller its own egress lets through")
		_, err = kubectl("-n", neighbour, "wait", "--for=condition=Ready", "pod/listener", "pod/caller", "--timeout=180s")
		Expect(err).NotTo(HaveOccurred())
		ip, err := kubectl("-n", neighbour, "get", "pod", "listener", "-o", "jsonpath={.status.podIP}")
		Expect(err).NotTo(HaveOccurred())
		listener = strings.TrimSpace(ip) + ":8000"
		Eventually(func() error {
			_, err := kubectl("-n", neighbour, "exec", "caller", "--", "curl", "-s", "-o", "/dev/null", "--connect-timeout", "3", "http://"+listener+"/")
			return err
		}, 60*time.Second, 3*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		for _, ns := range []string{namespace, neighbour} {
			_, _ = kubectl("delete", "ns", ns, "--ignore-not-found", "--wait=false")
		}
	})

	deployed := 0
	// deployWindow deploys agents [start, start+postureWindow) not yet deployed: those before
	// start are checked, or skipped by a focused run, and need no sandbox.
	deployWindow := func(start int) {
		deployed = max(deployed, start)
		end := start + postureWindow
		var manifest strings.Builder
		for ; deployed < end && deployed < len(agents); deployed++ {
			a := agents[deployed]
			fmt.Fprintf(&manifest, `---
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata: {name: %s, namespace: %s}
spec:
%s  sandbox: {enabled: true}
  model: {backend: ExternalAPI, provider: openai, model: mockllm, apiKeySecret: posture-key}
  guardrails: {policyRef: posture-guardrails}
`, a.name, namespace, a.harness)
		}
		if manifest.Len() > 0 {
			applyManifestM15(manifest.String())
		}
	}

	for i, a := range agents {
		It("holds the posture for the "+a.name+" harness", func() {
			deployWindow(i)
			// Checked: its sandbox makes room for the window's next.
			DeferCleanup(func() {
				_, _ = kubectl("-n", namespace, "delete", "managedagent", a.name, "--ignore-not-found", "--wait=false")
			})
			var pod string
			Eventually(func(g Gomega) {
				out, err := kubectl("-n", namespace, "get", "managedagent", a.name, "-o",
					`jsonpath={.status.conditions[?(@.type=="SandboxReady")].status}`)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(out)).To(Equal("True"), out)
				// agent-sandbox names the pod after the Sandbox: the agent's own, or the one its
				// claim adopted from a pool.
				pod, err = kubectl("-n", namespace, "get", "sandboxes.agents.x-k8s.io", "-l", "platform.agentidp.io/agent="+a.name,
					"-o", "jsonpath={.items[0].metadata.name}")
				if err != nil || strings.TrimSpace(pod) == "" {
					pod, err = kubectl("-n", namespace, "get", "sandboxclaims.extensions.agents.x-k8s.io", "-l", "platform.agentidp.io/agent="+a.name,
						"-o", "jsonpath={.items[0].status.sandbox.name}")
				}
				g.Expect(err).NotTo(HaveOccurred())
				pod = strings.TrimSpace(pod)
				g.Expect(pod).NotTo(BeEmpty())
				phase, err := kubectl("-n", namespace, "get", "pod", pod, "-o", "jsonpath={.status.phase}")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(phase).To(Equal("Running"))
			}, 6*time.Minute, 5*time.Second).Should(Succeed())

			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			rep := conformance.Posture(ctx, conformance.PostureOptions{Client: cs, Namespace: namespace, Pod: pod, Refuse: []string{listener}})
			_, _ = fmt.Fprint(GinkgoWriter, rep.String())
			Expect(rep.Conformant()).To(BeTrue(), rep.String())
		})
	}
}
