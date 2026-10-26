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

// M47 [nightly]: the ACP-family CLIs keep a conversation through the gateway. OpenCode (an npm
// CLI on the ACP family's base image) and Hermes (a Python one, on its own) each answer two turns
// in one conversation, then a turn cancelled while mockllm holds it ends canceled, and the
// conversation's next turn still completes: the agent process kept per conversation lives
// between turns and through a cancel (ARC-14b's and ARC-15's round trip in a cluster, where M25b
// asserts only the contract's MUSTs). Tool calls through the gateway are M31b's.
var _ = Describe("M47: ACP-family CLIs [nightly] (a conversation's turns, a cancel and the turn after it, through the gateway)", Ordered, func() {
	conversationThroughGateway("e2e-m47", []conversationAgent{
		{"opencode", "OpenCode", "mockllm-slow-147"},
		{"hermes", "Hermes", "mockllm-slow-148"},
	})
})
