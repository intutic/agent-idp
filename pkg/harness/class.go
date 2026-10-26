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

import (
	"strings"

	corev1 "k8s.io/api/core/v1"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// UsesClass reports whether a harness type is run from a HarnessClass: anything but the
// built-in Declarative (kagent's own runtime), Custom (the agent's own image) and External
// (nothing runs).
func UsesClass(harnessType string) bool {
	switch harnessType {
	case "", platformv1beta1.HarnessTypeDeclarative, platformv1beta1.HarnessTypeCustom, platformv1beta1.HarnessTypeExternal:
		return false
	}
	return true
}

// ClassName is the HarnessClass a harness type names: the type, lowercased, since class names
// are Kubernetes object names and a type is written the way its framework spells itself
// (type LangGraph runs the class langgraph).
func ClassName(harnessType string) string {
	return strings.ToLower(harnessType)
}

// Container is what a harness container runs: its image and the command, args and env the
// agent and its class set. The platform's own environment (BuildEnv) is added by the builders.
// Port is where the agent's Agent Runtime Contract server listens (Port, 8080, unless the class
// names another); Bridge, when set, is the container that serves it beside this one.
type Container struct {
	Image   string
	Command []string
	Args    []string
	Env     []corev1.EnvVar
	Port    int32
	Bridge  *Container
}

// A2APort is where a class's agents serve the Agent Runtime Contract: its a2aPort, or Port.
func A2APort(class *platformv1beta1.HarnessClass) int32 {
	if class == nil || class.Spec.A2APort == 0 {
		return Port
	}
	return class.Spec.A2APort
}

// Resolve merges a harness spec over its class: the class's image, the agent's command and
// args when it sets them (else the class's), and the class's env overridden by name by the
// agent's. For a Custom harness class is nil and the spec is used as it stands.
func Resolve(spec platformv1beta1.HarnessSpec, class *platformv1beta1.HarnessClass) Container {
	if class == nil {
		return Container{Image: spec.Image, Command: spec.Command, Args: spec.Args, Env: podEnv(nil, spec.Env), Port: Port}
	}
	c := Container{
		Image:   class.Spec.Image.Reference(),
		Command: class.Spec.Defaults.Command,
		Args:    class.Spec.Defaults.Args,
		Env:     podEnv(class.Spec.Defaults.Env, spec.Env),
		Port:    A2APort(class),
	}
	if b := class.Spec.Bridge; b != nil {
		c.Bridge = &Container{Image: b.Image.Reference(), Command: b.Command, Args: b.Args, Port: c.Port}
	}
	if len(spec.Command) > 0 {
		c.Command = spec.Command
	}
	if len(spec.Args) > 0 {
		c.Args = spec.Args
	}
	return c
}

// podEnv renders defaults then own as Pod env vars, dropping each default own redefines.
func podEnv(defaults, own []platformv1beta1.HarnessEnvVar) []corev1.EnvVar {
	overridden := map[string]bool{}
	for _, e := range own {
		overridden[e.Name] = true
	}
	var env []corev1.EnvVar
	for _, e := range defaults {
		if !overridden[e.Name] {
			env = append(env, e.EnvVar())
		}
	}
	for _, e := range own {
		env = append(env, e.EnvVar())
	}
	return env
}

// A2A JSON-RPC versions a harness answers (HarnessClass capabilities.a2aVersions).
const (
	A2AVersion10 = "1.0"
	A2AVersion03 = "0.3"
)

// A2AVersions are the A2A versions a class's harness answers: what the class declares, or both,
// as the Agent Runtime Contract asks, when it declares none. A nil class (Custom) answers both.
func A2AVersions(class *platformv1beta1.HarnessClass) []string {
	if class == nil || len(class.Spec.Capabilities.A2AVersions) == 0 {
		return []string{A2AVersion10, A2AVersion03}
	}
	return class.Spec.Capabilities.A2AVersions
}
