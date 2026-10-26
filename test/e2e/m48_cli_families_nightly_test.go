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

// M48 [nightly]: the CLIs with adapters of their own keep a conversation through the gateway, as
// M47 checks the ACP family's: Pi (one RPC process per conversation), Roo Code (one stdin-stream
// process, its context through a restart in the transcript), DeepSeek dsh and Continue (one run
// per turn, each resuming its own session) answer two turns, a cancelled one, and the turn after.
var _ = Describe("M48: CLI families [nightly] (Pi, Roo Code, dsh and Continue: a conversation's turns, a cancel and the turn after, through the gateway)", Ordered, func() {
	conversationThroughGateway("e2e-m48", []conversationAgent{
		{"pi", "Pi", "mockllm-slow-149"},
		{"roocode", "RooCode", "mockllm-slow-150"},
		{"dsh", "DSH", "mockllm-slow-151"},
		{"continue", "Continue", "mockllm-slow-152"},
	})
})
