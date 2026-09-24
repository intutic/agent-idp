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
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M26: Workspace onboarding — binding a namespace to a Tenant is the whole onboarding step.
// The operator labels the namespace, renders the Tenant's quotas as a ResourceQuota and, on the
// kagent 1.0 path, provisions the namespace's Substrate WorkerPool and credential-policy entry
// (the two things the M4b gate used to do by hand). A Declarative agent then reaches
// AgentTemplateReady with no other preparation, and the tenant's maxAgents holds at admission.
var _ = Describe("M26: workspace onboarding (Tenant + Workspace → labelled namespace, ResourceQuota, Substrate WorkerPool + credential policy; maxAgents enforced at admission)", Ordered, func() {
	const (
		testNamespace = "e2e-m26"
		tenantName    = "e2e-m26-acme"
		agentName     = "onboarded-agent"
	)
	apply := func(manifest string) {
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		out, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), out)
	}
	agentManifest := func(name string) string {
		return fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: Declarative
    systemMessage: "You are onboarded."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
`, name, testNamespace)
	}

	BeforeAll(func() {
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		apply(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: Tenant
metadata:
  name: %s
spec:
  quotas:
    maxAgents: 2
`, tenantName))
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "managedagent", "--all", "--ignore-not-found", "--wait=true", "--timeout=180s"))
		_, _ = utils.Run(exec.Command("kubectl", "-n", testNamespace, "delete", "workspace", "--all", "--ignore-not-found", "--wait=true", "--timeout=120s"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "tenant", tenantName, "--ignore-not-found"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "workspaces,managedagents,resourcequotas,workerpools.ate.dev", "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "objects:\n%s\n", out)
		}
	})

	It("onboards the namespace: tenant label, ResourceQuota from the Tenant's quotas, and on kagent 1.0 the Substrate pool and policy entry", func() {
		onboardNamespaceForKagent(testNamespace, tenantName)

		label, err := utils.Run(exec.Command("kubectl", "get", "ns", testNamespace, "-o", `jsonpath={.metadata.labels.platform\.agentidp\.io/tenant}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(label)).To(Equal(tenantName))

		hard, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "resourcequota", "agentidp-tenant", "-o", `jsonpath={.spec.hard}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(hard).To(ContainSubstring(`"count/managedagents.platform.agentidp.io":"2"`))

		if !kagentIsV1alpha2() {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "workerpool.ate.dev", "kagent-default", "-o",
				`jsonpath={.spec.replicas}|{.status.readyReplicas}|{.spec.workerImage}`))
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(HavePrefix("1|1|ghcr.io/kagent-dev/substrate/ateom-gvisor"), "pool: %s", out)
			policy, err := utils.Run(exec.Command("kubectl", "-n", "ate-system", "get", "configmap", "k8s-credential-provider-namespace-policy", "-o",
				`jsonpath={.data.namespace-policy\.yaml}`))
			Expect(err).NotTo(HaveOccurred())
			Expect(policy).To(ContainSubstring(`"atespace":"` + testNamespace + `"`))
			Expect(policy).To(ContainSubstring(`"atespace":"kagent"`), "the chart's own entry must survive the operator's merge")
			sel, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "networkpolicy", "agentidp-workerpool-kagent-default", "-o",
				`jsonpath={.spec.podSelector.matchLabels.ate\.dev/worker-pool}`))
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(sel)).To(Equal("kagent-default"), "the pool's workers are covered by an owned NetworkPolicy")
		}
	})

	It("a Declarative agent in the onboarded namespace becomes Ready with no hand-made pool", func() {
		apply(agentManifest(agentName))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName, "-o",
				`jsonpath={.spec.tenantRef}|{.status.conditions[?(@.type=="HarnessReady")].status}|{.status.conditions[?(@.type=="HarnessReady")].reason}`))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(HavePrefix(tenantName+"|True|"), "tenantRef must be inferred from the Workspace and the harness must be ready: %s", out)
		}, 8*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("enforces the pool's NetworkPolicy: a pod outside the namespace cannot reach a Substrate worker", func() {
		if kagentIsV1alpha2() {
			Skip("no Substrate WorkerPool on the kagent 0.10.x lane")
		}
		workerIP, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "pods", "-l", "ate.dev/worker-pool=kagent-default",
			"-o", "jsonpath={.items[0].status.podIP}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(workerIP)).NotTo(BeEmpty())
		outsider := testNamespace + "-outsider"
		_, err = utils.Run(exec.Command("kubectl", "create", "ns", outsider))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", outsider, "--ignore-not-found", "--wait=false"))
		})
		// Positive control first: the outsider pod has network (the gateway answers), so a
		// failure against the worker is the policy, not a broken probe.
		// Not `kubectl run --rm -i`: on a call this short it returns only the attach banner
		// (see m15's curl-pod doc). Run to completion, read the logs, delete.
		probe := func(name, target string) string {
			script := fmt.Sprintf("curl -sS -o /dev/null -w '%%{http_code}' -m 8 %s && echo REACHED || echo BLOCKED", target)
			_, err := utils.Run(exec.Command("kubectl", "-n", outsider, "run", name, "--image=curlimages/curl:latest",
				"--restart=Never", "--command", "--", "sh", "-c", script))
			Expect(err).NotTo(HaveOccurred())
			Eventually(func(g Gomega) {
				phase, err := utils.Run(exec.Command("kubectl", "-n", outsider, "get", "pod", name, "-o", "jsonpath={.status.phase}"))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(phase)).To(Equal("Succeeded"))
			}, 90*time.Second, 3*time.Second).Should(Succeed())
			out, err := utils.Run(exec.Command("kubectl", "-n", outsider, "logs", name))
			Expect(err).NotTo(HaveOccurred())
			_, _ = utils.Run(exec.Command("kubectl", "-n", outsider, "delete", "pod", name, "--ignore-not-found", "--wait=false"))
			return out
		}
		Expect(probe("control", "http://agentidp-gateway.agentidp-system.svc.cluster.local/")).To(ContainSubstring("REACHED"))
		Expect(probe("worker", fmt.Sprintf("http://%s:8080/readyz", strings.TrimSpace(workerIP)))).To(ContainSubstring("BLOCKED"),
			"the Workspace-owned pool policy admits ingress from ate-system and kagent only")
	})

	It("denies the agent that would exceed the tenant's maxAgents", func() {
		apply(agentManifest(agentName + "-2"))
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(agentManifest(agentName + "-3"))
			out, err := utils.Run(cmd)
			g.Expect(err).To(HaveOccurred(), "a third agent must be denied: %s", out)
			g.Expect(out).To(ContainSubstring("quotas.maxAgents"))
		}, 60*time.Second, 3*time.Second).Should(Succeed())
	})
})
