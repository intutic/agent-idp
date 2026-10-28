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

package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// HarnessClassImage is a harness class's container image: a repository and exactly one of a
// tag or a digest. A digest pins the install; it wins over nothing, because both are refused.
// +kubebuilder:validation:XValidation:rule="has(self.tag) != has(self.digest)",message="set exactly one of image.tag and image.digest"
type HarnessClassImage struct {
	// repository is the image repository, e.g. ghcr.io/intutic/harness-langgraph.
	// +kubebuilder:validation:MinLength=1
	// +required
	Repository string `json:"repository"`

	// tag is the image tag.
	// +kubebuilder:validation:MinLength=1
	// +optional
	Tag string `json:"tag,omitempty"`

	// digest pins the image, as sha256:<64 hex>.
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	// +optional
	Digest string `json:"digest,omitempty"`
}

// Reference returns the pullable image reference: repository@digest, or repository:tag.
func (i HarnessClassImage) Reference() string {
	if i.Digest != "" {
		return i.Repository + "@" + i.Digest
	}
	return i.Repository + ":" + i.Tag
}

// Tool protocols a harness class can declare it reads (HarnessClassCapabilities.ToolProtocols).
const (
	ToolProtocolMCP  = "mcp"
	ToolProtocolUTCP = "utcp"
)

// HarnessClassCapabilities is what a harness of this class does with what the platform hands
// it. Admission reads them: an agent binding a tool its class cannot speak is refused, and one
// asking for something its class does not use is warned.
type HarnessClassCapabilities struct {
	// toolCalling says the harness lets the model call the tools bound to the agent, as opposed
	// to only listing them on its agent card.
	// +optional
	ToolCalling bool `json:"toolCalling,omitempty"`

	// toolProtocols are the tool protocols the harness reads: mcp (TOOL_<NAME>_URL is an MCP
	// server) and utcp (TOOL_<NAME>_URL is a UTCP manual). An agent binding a UTCP tool needs
	// a class that lists utcp.
	// +listType=set
	// +kubebuilder:validation:items:Enum=mcp;utcp
	// +optional
	ToolProtocols []string `json:"toolProtocols,omitempty"`

	// workspace says the harness works in AGENTIDP_WORKSPACE, so a sandbox.workspace volume is
	// of use to it.
	// +optional
	Workspace bool `json:"workspace,omitempty"`

	// asyncTasks says a turn runs as a task (Agent Runtime Contract 0.3, ARC-14): a send that asks
	// not to wait answers the task at once, and GetTask follows it. A RuntimeConnector needs it.
	// +optional
	AsyncTasks bool `json:"asyncTasks,omitempty"`

	// cancel says CancelTask stops a running turn and what it started (ARC-15).
	// +optional
	Cancel bool `json:"cancel,omitempty"`

	// inputRequired says a turn can wait for its caller (input-required), for example on an
	// approval the caller may give, and continues on the caller's next message.
	// +optional
	InputRequired bool `json:"inputRequired,omitempty"`

	// vendorModels are the vendors whose hosted models the harness can call
	// (ManagedAgent.spec.model.backend Vendor): its CLI speaks that vendor's protocol.
	// +listType=set
	// +kubebuilder:validation:items:Enum=anthropic;cursor;devin
	// +optional
	VendorModels []string `json:"vendorModels,omitempty"`

	// modelAPI is the model API the harness calls at its model URL: openai (Chat Completions,
	// the default), responses (OpenAI's Responses API), anthropic (Messages) or gemini (the
	// Gemini API). intutic-proxy governs each of them (the guardian translates the Gemini API for
	// the proxy, docs/guides/intutic.md).
	// +kubebuilder:validation:Enum=openai;responses;anthropic;gemini
	// +optional
	ModelAPI string `json:"modelAPI,omitempty"`

	// toolGates: the harness asks Intutic's tool-call gate (AGENTIDP_INTUTIC_GATE_URL) before each call to
	// a platform tool, as the catalog's harness shim does, so a GuardrailPolicy's
	// intutic.toolGates can govern it (docs/guides/intutic.md).
	// +optional
	ToolGates bool `json:"toolGates,omitempty"`

	// intuticHooks is Intutic's name for the coding CLI the harness runs, whose own hook gate
	// covers the CLI's own tools (its shell, its file edits) under a GuardrailPolicy's
	// intutic.toolGates: the gates sidecar installs it (`intutic gates install --harness`), and
	// the harness shim links it into the CLI's config. Unset, the gates cover the platform's tools
	// alone.
	// +kubebuilder:validation:Enum=claude-code;codex;goose;openhands;opencode;hermes;grok;cline;antigravity;openclaw;github-copilot;pi;dsh;cursor
	// +optional
	IntuticHooks string `json:"intuticHooks,omitempty"`

	// eventStream says the harness reports a turn's steps as it runs (§3a "Steps"):
	// thinking, tool calls and their results, numbered by agentidp.seq.
	// +optional
	EventStream bool `json:"eventStream,omitempty"`

	// a2aVersions are the A2A JSON-RPC versions the harness answers: 1.0 (SendMessage) and 0.3
	// (message/send). Unset means both, as the Agent Runtime Contract asks. A harness that
	// answers only one still serves clients of both: the gateway translates the other.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:Enum="1.0";"0.3"
	// +optional
	A2AVersions []string `json:"a2aVersions,omitempty"`

	// kagentBYO says the image carries arc-kagent-bridge (/usr/local/bin/arc-kagent-bridge,
	// sdk/go/arc/cmd/arc-kagent-bridge), so on kagent 1.0 an agent of this class can run as a
	// kagent byo Harness (spec.sandbox.enabled: false) rather than in agent-sandbox. kagent runs
	// the bridge with the harness's command after it, so the class names that command
	// (defaults.command), and an agent running it this way needs the image pinned by digest.
	// +optional
	KagentBYO bool `json:"kagentBYO,omitempty"`
}

// HarnessClassDefaults are container settings every agent of the class starts from. An agent's
// own spec.harness.command and args replace them; its env is merged over them by name.
// +kubebuilder:validation:XValidation:rule="!has(self.env) || self.env.all(e, !e.name.startsWith('AGENTIDP_') && !e.name.startsWith('TOOL_') && !e.name.startsWith('INTUTIC_') && !(e.name.upperAscii() in ['HTTP_PROXY', 'HTTPS_PROXY', 'NO_PROXY']))",message="defaults.env may not set a name the platform sets itself: any AGENTIDP_*, TOOL_* or INTUTIC_* name (Intutic's gates read those), or HTTP_PROXY, HTTPS_PROXY or NO_PROXY in either case"
type HarnessClassDefaults struct {
	// command replaces the image's entrypoint.
	// +optional
	Command []string `json:"command,omitempty"`

	// args are the arguments to the entrypoint.
	// +optional
	Args []string `json:"args,omitempty"`

	// env adds environment variables. The names the platform sets itself are refused, by the
	// same rule as a ManagedAgent's spec.harness.env.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Env []HarnessEnvVar `json:"env,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.capabilities) || !has(self.capabilities.kagentBYO) || !self.capabilities.kagentBYO || (has(self.defaults) && has(self.defaults.command) && size(self.defaults.command) > 0)",message="capabilities.kagentBYO needs defaults.command: kagent runs arc-kagent-bridge with the harness's command after it"
// +kubebuilder:validation:XValidation:rule="!has(self.bridge) || (has(self.a2aPort) && self.a2aPort != 8080)",message="a bridge serves the contract beside the harness container, on a port of its own: set a2aPort, and not to 8080"
// +kubebuilder:validation:XValidation:rule="!has(self.bridge) || !has(self.capabilities) || !has(self.capabilities.kagentBYO) || !self.capabilities.kagentBYO",message="a class with a bridge runs in agent-sandbox, not as a kagent byo Harness"

// HarnessClassSpec registers one harness type. A ManagedAgent's spec.harness.type names the
// class it runs, matched case-insensitively (type LangGraph runs the class langgraph), so the
// platform's built-in types and any an installation adds are resolved the same way.
type HarnessClassSpec struct {
	// description says what the harness is, for people choosing one.
	// +optional
	Description string `json:"description,omitempty"`

	// image is the harness container every agent of this class runs.
	// +required
	Image HarnessClassImage `json:"image"`

	// capabilities are what the harness does with the tools and workspace it is given.
	// +optional
	Capabilities HarnessClassCapabilities `json:"capabilities,omitempty"`

	// defaults are container settings every agent of the class starts from.
	// +optional
	Defaults HarnessClassDefaults `json:"defaults,omitempty"`

	// a2aPort is the port the agent's Agent Runtime Contract server listens on in its sandbox:
	// 8080, the contract's, when unset. A class whose own container keeps 8080 for another
	// protocol (the AWS AgentCore Runtime contract's /invocations) names the port its bridge
	// serves the contract on.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	A2APort int32 `json:"a2aPort,omitempty"`

	// bridge is a second container every agent's sandbox runs beside the harness's: it serves
	// the Agent Runtime Contract on a2aPort and drives the harness container's own protocol on
	// localhost. It gets the platform's environment as the harness container does.
	// +optional
	Bridge *HarnessClassBridge `json:"bridge,omitempty"`
}

// HarnessClassBridge is the container that serves the Agent Runtime Contract for a harness whose
// own container speaks another protocol.
type HarnessClassBridge struct {
	// image is the bridge's container image.
	// +required
	Image HarnessClassImage `json:"image"`

	// command replaces the bridge image's entrypoint.
	// +optional
	Command []string `json:"command,omitempty"`

	// args are the arguments to the entrypoint.
	// +optional
	Args []string `json:"args,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Repository",type=string,JSONPath=`.spec.image.repository`
// +kubebuilder:printcolumn:name="Tool Calling",type=boolean,JSONPath=`.spec.capabilities.toolCalling`
// +kubebuilder:validation:XValidation:rule="!(self.metadata.name in ['declarative','custom','external'])",message="declarative, custom and external are built-in harness types, not classes"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z][a-z0-9]*(-[a-z0-9]+)*$')",message="a HarnessClass name is lowercase letters and digits in dash-separated words, starting with a letter, so a harness.type can name it"

// HarnessClass is a harness type an installation offers: the image a ManagedAgent of that
// spec.harness.type runs, what it does with the tools it is given, and the container settings it
// starts from. Cluster-scoped and referenced by name, like a StorageClass; no status of its own.
type HarnessClass struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the harness type.
	// +required
	Spec HarnessClassSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// HarnessClassList contains a list of HarnessClass
type HarnessClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []HarnessClass `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &HarnessClass{}, &HarnessClassList{})
		return nil
	})
}
