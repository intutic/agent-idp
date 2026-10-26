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
	. "github.com/onsi/ginkgo/v2"
)

// M50 [nightly]: the server-shaped catalog harnesses keep a conversation through the gateway, as
// M47 to M49 check the CLIs and frameworks: two turns, a cancelled one, and the turn after.
//   - AgentCore: a sample image written to the AWS AgentCore Runtime contract, behind its bridge
//     (arc-agentcore, a second container on the class's a2aPort).
//   - agentico: DoorDash's Agentic Orchestrator, its supervisor on OpenCode, a server per
//     conversation.
//   - Open WebUI: its chat pipeline over its API. Its image is large, so it is built and checked in
//     CI, and on a laptop only when asked.
//
// M25, M25b and M31b hold the contract and the tool calls for each.
var _ = Describe("M50: server harnesses [nightly] (AgentCore through its bridge, agentico, Open WebUI: a conversation's turns, a cancel and the turn after, through the gateway)", Ordered, func() {
	conversationThroughGateway("e2e-m50", []conversationAgent{
		{"agentcore", "AgentCore", "mockllm-slow-157"},
		{"agentico", "Agentico", "mockllm-slow-158"},
		{"openwebui", "OpenWebUI", "mockllm-slow-159"},
	})
})
