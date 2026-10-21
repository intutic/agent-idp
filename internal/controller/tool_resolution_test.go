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

package controller

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/harness"
	"github.com/intutic/agent-idp/pkg/kagent"
)

var _ = Describe("resolveAgentTools", func() {
	It("names every tool's protocol, passes toolNames on, and finds a RemoteMCPServer's token through its header Secret", func() {
		suffix := randSuffix()
		header := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "notes-token-" + suffix, Namespace: testDefaultNamespace},
			Data:       kagent.BearerHeaderSecretData([]byte("t0ken")),
		}
		Expect(k8sClient.Create(ctx, header)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, header) })
		server, err := kagent.BuildRemoteMCPServer(kagent.V1alpha2, testDefaultNamespace, "notes-"+suffix, "notes",
			"http://memory-mcp.agentidp-system.svc.cluster.local/mcp/"+testDefaultNamespace+"/notes", header.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Create(ctx, server)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, server) })
		bare, err := kagent.BuildRemoteMCPServer(kagent.V1alpha2, testDefaultNamespace, "open-"+suffix, "open", "http://open.tools.svc/mcp", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Create(ctx, bare)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, bare) })

		ma := &platformv1beta1.ManagedAgent{ObjectMeta: metav1.ObjectMeta{Name: "tools-" + suffix, Namespace: testDefaultNamespace},
			Spec: platformv1beta1.ManagedAgentSpec{Tools: []platformv1beta1.ToolSpec{
				{Name: "notes", Kind: "RemoteMCPServer", ToolNames: []string{"memory_read", "memory_search"}},
				{Name: "open", Kind: "RemoteMCPServer"},
				{Name: "search", Kind: "Service", URL: "http://search:9090/mcp"},
				{Name: "weather", Kind: "UTCP", URL: "http://weather/utcp"},
			}}}
		ma.Spec.Tools[0].Name = server.GetName()
		ma.Spec.Tools[1].Name = bare.GetName()

		resolved, err := resolveAgentTools(ctx, k8sClient, kagent.V1alpha2, ma)
		Expect(err).NotTo(HaveOccurred())
		Expect(resolved).To(HaveLen(4))
		byName := map[string]harness.ResolvedTool{}
		for _, rt := range resolved {
			byName[rt.Name] = rt.ResolvedTool
		}
		notes := byName[server.GetName()]
		Expect(notes.Protocol).To(Equal(harness.ToolProtocolMCP))
		Expect(notes.CredentialSecretName).To(Equal(header.Name), "the Secret the server's Authorization header reads")
		Expect(notes.ToolNames).To(Equal([]string{"memory_read", "memory_search"}))
		Expect(byName[bare.GetName()].CredentialSecretName).To(BeEmpty(), "a server that sends no header has no token")
		Expect(byName["search"].Protocol).To(Equal(harness.ToolProtocolMCP))
		Expect(byName["weather"].Protocol).To(Equal(harness.ToolProtocolUTCP))

		env := map[string]map[string]any{}
		for _, e := range harness.BuildEnv(ma, "", "", envTools(resolved), "") {
			m := e.(map[string]any)
			env[m["name"].(string)] = m
		}
		prefix := "TOOL_NOTES_" + strings.ToUpper(suffix) + "_"
		Expect(env[prefix+"PROTOCOL"]["value"]).To(Equal("mcp"))
		Expect(env[prefix+"TOOLS"]["value"]).To(Equal("memory_read,memory_search"))
		ref := env[prefix+"TOKEN"]["valueFrom"].(map[string]any)["secretKeyRef"].(map[string]any)
		Expect(ref["name"]).To(Equal(header.Name))
		Expect(ref["key"]).To(Equal(kagent.RemoteMCPServerCredentialKey), "the bare token, never the Bearer header")
	})
})

var _ = Describe("shortToolHosts", func() {
	It("names the RemoteMCPServer tools Substrate's egress cannot resolve, and only those", func() {
		tool := func(name, kind, url string) resolvedAgentTool {
			return resolvedAgentTool{ResolvedTool: harness.ResolvedTool{Name: name, URL: url}, Kind: kind}
		}
		Expect(shortToolHosts([]resolvedAgentTool{
			tool("bare", toolRefKindRemoteMCPServer, "http://tools-mcp:8080/mcp"),
			tool("svc", toolRefKindRemoteMCPServer, "http://tools-mcp.team.svc:8080/mcp"),
			tool("full", toolRefKindRemoteMCPServer, "http://tools-mcp.team.svc.cluster.local:8080/mcp"),
			tool("public", toolRefKindRemoteMCPServer, "https://mcp.example.com/mcp"),
			tool("ip", toolRefKindRemoteMCPServer, "http://10.0.0.5:8080/mcp"),
			tool("not-kagent", "Service", "http://tools-mcp:8080/mcp"),
		})).To(Equal([]string{"bare", "svc"}))
	})
})
