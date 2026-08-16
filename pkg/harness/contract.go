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

package harness

// HTTP contract every first-party harness image (images/harness-echo, and any future
// catalog wrapper) exposes when invoked directly — i.e. sandboxed harnesses, which have no
// A2A gateway in front of them the way kagent-routed agents do (see pkg/sandbox's
// SandboxServiceFQDN doc). kagent-routed harnesses speak kagent's own A2A protocol instead
// (pkg/kagent), never this contract.
const (
	Port        = 8080
	TasksPath   = "/v1/tasks"
	HealthzPath = "/healthz"
	ReadyzPath  = "/readyz"
)
