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
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/intutic/agent-idp/test/utils"
)

// M17's milestone-closing scenario: a real External Secrets Operator install (ESO itself,
// per D7, is hack/kind/bootstrap.sh's own imperative step 12/14 — not a Helm dependency of
// this chart) actually materializes credentials this operator's own code depends on, proven
// two ways per this milestone's own scope split:
//
//  1. A ManagedAgent's spec.model.apiKeySecret Secret — pre-provisioned declaratively via an
//     ExternalSecret (the same shape charts/agent-idp/templates/externalsecrets/
//     provider-keys.yaml renders, applied directly here rather than through a live `helm
//     upgrade --set` mid-suite, matching every other e2e suite's self-contained-fixture
//     convention over a chart-values dependency) — proving a ManagedAgent goes Ready off a
//     credential this operator never saw in plaintext at apply time.
//  2. A ToolBinding's credentialSource=external path (M17.3, internal/controller/
//     toolbinding_controller.go's reconcileExternalCredential) — the operator creates the
//     ExternalSecret itself and waits for ESO to materialize it, then patches the SAME
//     RemoteMCPServer headersFrom the credentialSource=secret path does (M13). This suite
//     does NOT re-prove the full kagent Agent declarative.tools[] wiring or a real MCP
//     handshake — m13_toolbinding_test.go already covers that deeply; this suite's own new
//     surface is purely "does ESO's materialized credential actually reach the same place
//     the secret path's credential does."
//
// Both use ESO's built-in "fake" provider (static in-spec data, no real cloud credentials
// needed — see charts/agent-idp/dev-values.yaml's externalSecrets.provider doc) via a
// test-scoped SecretStore, not the chart's own one: keeps this suite fully self-contained
// and, for the rotation assertion below, able to mutate the backing data directly.
//
// Assumes hack/kind/bootstrap.sh has already stood up the full dev cluster including
// External Secrets Operator (step 12/14) and this chart's own credentialSource=external
// RBAC (external-secrets.io/externalsecrets in config/rbac/role.yaml).
var _ = Describe("M17: External Secrets Operator (fake-provider SecretStore -> ExternalSecret -> model key + tool credential materialized; rotation propagates)", Ordered, func() {
	const (
		testNamespace  = "e2e-m17"
		storeName      = "e2e-m17-store"
		agentName      = "eso-agent"
		modelKeySecret = "eso-openai-key"
		toolServerName = "eso-mock-mcp-tool"
		bindingName    = "eso-tool-binding"
		mockMCPURL     = "http://mock-mcp.agentidp-system.svc.cluster.local:8080/mcp"

		modelRemoteKey = "e2e-m17-model-key"
		modelKeyValue  = "sk-e2e-m17-original"
		toolRemoteKey  = "e2e-m17-tool-key"
		toolKeyValueV1 = "e2e-m17-tool-token-v1"
		toolKeyValueV2 = "e2e-m17-tool-token-v2"
	)

	BeforeAll(func() {
		By("creating the test namespace")
		_, err := utils.Run(exec.Command("kubectl", "create", "ns", testNamespace))
		Expect(err).NotTo(HaveOccurred())
		onboardNamespaceForKagent(testNamespace, "")

		By("creating a test-scoped SecretStore against ESO's built-in fake provider")
		applyManifestM17(fmt.Sprintf(`
apiVersion: external-secrets.io/v1
kind: SecretStore
metadata:
  name: %s
  namespace: %s
spec:
  provider:
    fake:
      data:
      - key: %s
        value: %s
        version: v1
      - key: %s
        value: %s
        version: v1
`, storeName, testNamespace, modelRemoteKey, modelKeyValue, toolRemoteKey, toolKeyValueV1))

		By("creating the RemoteMCPServer object credentialSource=external will patch")
		rmcp := fmt.Sprintf(`
apiVersion: kagent.dev/%s
kind: RemoteMCPServer
metadata:
  name: %s
  namespace: %s
spec:
  description: "M17 e2e mock MCP tool"
  url: %s
`, kagentAPIVersion(), toolServerName, testNamespace, mockMCPURL)
		applyManifestM17(rmcp)
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", testNamespace, "--ignore-not-found", "--wait=false"))
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get",
				"managedagents,toolbindings,externalsecrets.external-secrets.io,secretstores.external-secrets.io,remotemcpservers.kagent.dev",
				"-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "M17 objects:\n%s\n", out)
		}
	})

	It("materializes a ManagedAgent's model API key via ExternalSecret and reaches Ready off it", func() {
		By("applying the ExternalSecret that materializes this agent's own apiKeySecret Secret")
		applyManifestM17(fmt.Sprintf(`
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: %s
  namespace: %s
spec:
  secretStoreRef:
    name: %s
    kind: SecretStore
  target:
    name: %s
  refreshInterval: 5s
  data:
  - secretKey: api-key
    remoteRef:
      key: %s
      # ESO's fake provider requires an EXACT version match against its configured data
      # entries (found live — see ToolBindingExternalRef.Version's doc for the detail);
      # every fake-backed lookup in this suite pins "v1" to match the SecretStore above.
      version: v1
`, modelKeySecret, testNamespace, storeName, modelKeySecret, modelRemoteKey))

		By("waiting for ESO to materialize the target Secret with the fake provider's static value")
		wantB64 := base64.StdEncoding.EncodeToString([]byte(modelKeyValue))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "secret", modelKeySecret,
				"-o", "jsonpath={.data.api-key}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal(wantB64))
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("applying a ManagedAgent referencing that ESO-materialized Secret as its apiKeySecret")
		applyManifestM17(fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ManagedAgent
metadata:
  name: %s
  namespace: %s
spec:
  harness:
    type: Declarative
    systemMessage: "You are a helpful assistant."
  model:
    backend: ExternalAPI
    provider: openai
    model: mockllm
    apiKeySecret: %s
`, agentName, testNamespace, modelKeySecret))

		By("confirming the ManagedAgent reaches ModelReady/HarnessReady off a credential it never saw in plaintext at apply time")
		jsonPath := `jsonpath={.status.conditions[?(@.type=="ModelReady")].status}` +
			`{"\n"}{.status.conditions[?(@.type=="HarnessReady")].status}`
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "managedagent", agentName,
				"-o", jsonPath))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True\nTrue"))
		}, 90*time.Second, 2*time.Second).Should(Succeed())
	})

	It("brokers a tool credential via credentialSource=external, patches the RemoteMCPServer, and propagates rotation", func() {
		By("applying the ToolBinding with credentialSource=external, pointed at the test-scoped SecretStore")
		tb := fmt.Sprintf(`
apiVersion: platform.agentidp.io/v1beta1
kind: ToolBinding
metadata:
  name: %s
  namespace: %s
spec:
  agentRef: %s
  toolRef:
    kind: RemoteMCPServer
    name: %s
  credentialSource: external
  externalRef:
    secretStoreRef: %s
    key: %s
    version: v1
    refreshInterval: 5s
`, bindingName, testNamespace, agentName, toolServerName, storeName, toolRemoteKey)
		applyManifestM17(tb)

		By("waiting for the ToolBinding to report Bound and CredentialReady=True/ExternalSecretMaterialized")
		jsonPath := `jsonpath={.status.conditions[?(@.type=="Bound")].status}` +
			`{"\n"}{.status.conditions[?(@.type=="CredentialReady")].status}` +
			`{"\n"}{.status.conditions[?(@.type=="CredentialReady")].reason}`
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "toolbinding", bindingName,
				"-o", jsonPath))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True\nTrue\nExternalSecretMaterialized"))
		}, 45*time.Second, 2*time.Second).Should(Succeed())

		credName := "tb-" + bindingName + "-cred"
		By("confirming the RemoteMCPServer's headersFrom reads the Bearer header Secret derived from the ExternalSecret's materialized one")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "remotemcpservers.kagent.dev",
				toolServerName, "-o", "jsonpath={.spec.headersFrom[0].valueFrom.name}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal(credName + "-header"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("confirming the materialized Secret carries the fake provider's original value")
		wantV1 := base64.StdEncoding.EncodeToString([]byte(toolKeyValueV1))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "secret", credName,
				"-o", "jsonpath={.data.api-key}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal(wantV1))
		}, 15*time.Second, 2*time.Second).Should(Succeed())

		By("rotating the backend value (patching the SecretStore's own fake data, not the Secret) and confirming it propagates to the SAME Secret the RemoteMCPServer already points at")
		// version stays "v1" on both entries — only the VALUE changes. This is deliberate:
		// the ToolBinding's own externalRef pins version: v1 (required by the fake
		// provider's exact-match semantics, see ToolBindingExternalRef.Version's doc), and
		// real rotation at a backend changes a secret's VALUE without requiring every
		// consumer to bump a pinned version reference — bumping the fake data's version here
		// too would test "the ref was manually re-pointed," not "rotation propagates".
		applyManifestM17(fmt.Sprintf(`
apiVersion: external-secrets.io/v1
kind: SecretStore
metadata:
  name: %s
  namespace: %s
spec:
  provider:
    fake:
      data:
      - key: %s
        value: %s
        version: v1
      - key: %s
        value: %s
        version: v1
`, storeName, testNamespace, modelRemoteKey, modelKeyValue, toolRemoteKey, toolKeyValueV2))

		wantV2 := base64.StdEncoding.EncodeToString([]byte(toolKeyValueV2))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "secret", credName,
				"-o", "jsonpath={.data.api-key}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal(wantV2))
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("confirming the Bearer header follows the rotation, and the RemoteMCPServer's own headersFrom pointer never had to change")
		wantHeader := base64.StdEncoding.EncodeToString([]byte("Bearer " + toolKeyValueV2))
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "secret", credName+"-header",
				"-o", "jsonpath={.data.authorization}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal(wantHeader))
		}, 90*time.Second, 3*time.Second).Should(Succeed())
		out, err := utils.Run(exec.Command("kubectl", "-n", testNamespace, "get", "remotemcpservers.kagent.dev",
			toolServerName, "-o", "jsonpath={.spec.headersFrom[0].valueFrom.name}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal(credName + "-header"))
	})
})

func applyManifestM17(manifest string) {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	Expect(err).NotTo(HaveOccurred())
}
