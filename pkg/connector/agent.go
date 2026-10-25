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

package connector

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/harness"
)

// AgentProblem says why ma cannot serve a connector's runtime, or "" when it can: each task runs
// as a turn sent without waiting, in a conversation of its own, so the agent needs a session per
// conversation (sandbox.scope: session, or a kagent agent, whose sessions are kagent's) and a
// harness that runs turns as tasks (its HarnessClass's capabilities.asyncTasks; a Custom image's
// is the image author's to keep).
func AgentProblem(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) (string, error) {
	if !ma.Spec.Sandbox.SessionScoped() && harness.RuntimeOf(ma) != harness.RuntimeKagent {
		return fmt.Sprintf("ManagedAgent %s runs one sandbox for every conversation: a connector's agent needs sandbox.scope: session", ma.Name), nil
	}
	if !harness.UsesClass(ma.Spec.Harness.Type) {
		return "", nil
	}
	class := &platformv1beta1.HarnessClass{}
	if err := c.Get(ctx, client.ObjectKey{Name: harness.ClassName(ma.Spec.Harness.Type)}, class); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("ManagedAgent %s's HarnessClass %s does not exist", ma.Name, harness.ClassName(ma.Spec.Harness.Type)), nil
		}
		return "", err
	}
	if !class.Spec.Capabilities.AsyncTasks {
		return fmt.Sprintf("ManagedAgent %s's HarnessClass %s does not run turns as tasks (capabilities.asyncTasks)", ma.Name, class.Name), nil
	}
	return "", nil
}
