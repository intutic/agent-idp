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

// M49 [nightly]: the TypeScript catalog harnesses, on the TypeScript ARC SDK, keep a conversation
// through the gateway, as M47 and M48 check the CLIs: each answers two turns, a cancelled one (the
// SDK aborts the turn's signal, which the framework's model call is given), and the turn after.
// Mastra and the Vercel AI SDK run in-process; eve is served by its own server in the sandbox, its
// session driven over eve's API; the AI SDK Harness drives OpenCode through its ACP bridge. M25
// and M25b hold the contract for all five, M31b their tool calls.
var _ = Describe("M49: TypeScript frameworks [nightly] (Mastra, Vercel AI, eve, AI SDK Harness: a conversation's turns, a cancel and the turn after, through the gateway)", Ordered, func() {
	conversationThroughGateway("e2e-m49", []conversationAgent{
		{"mastra", "Mastra", "mockllm-slow-153"},
		{"vercelai", "VercelAI", "mockllm-slow-154"},
		{"eve", "Eve", "mockllm-slow-155"},
		{"aisdkharness", "AISDKHarness", "mockllm-slow-156"},
	})
})
