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

	. "github.com/onsi/gomega"
)

// mcpRequest is one MCP 2026-07-28 request, the only revision the platform's MCP servers speak:
// its JSON body (the version and client identity in params._meta) and the curl -H arguments
// mirroring the version, the method and, for tools/call, the tool's name.
func mcpRequest(method string, params map[string]any) (body string, headers []string) {
	p := map[string]any{}
	for k, v := range params {
		p[k] = v
	}
	p["_meta"] = map[string]any{
		"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "agentidp-e2e", "version": "1"},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "1", "method": method, "params": p})
	Expect(err).NotTo(HaveOccurred())
	headers = []string{"-H", "MCP-Protocol-Version: 2026-07-28", "-H", "Mcp-Method: " + method}
	if name, ok := params["name"].(string); ok && method == "tools/call" {
		headers = append(headers, "-H", "Mcp-Name: "+name)
	}
	return string(raw), headers
}
