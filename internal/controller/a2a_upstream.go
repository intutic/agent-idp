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
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/harness"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/sandbox"
)

// An agent's A2A upstream: the server that answers it behind the gateway, and the A2A versions
// that server speaks. Clients reach every agent in A2A 1.0 and 0.3 (its card says so); when the
// upstream speaks only one, the gateway routes the agent through the session router, which
// translates the other (pkg/sessionrouter's translate.go).

// a2aUpstreamVersions are the versions ma's upstream answers: both for a harness written to the
// Agent Runtime Contract and for a kagent 1.0 instance (the router's bridge serves both), 0.3
// for kagent 0.10's own A2A server (a Declarative agent there), and what the class declares for
// a class-run harness, wherever it runs.
func a2aUpstreamVersions(ctx context.Context, c client.Reader, api kagent.API, ma *platformv1beta1.ManagedAgent) ([]string, error) {
	switch {
	case servedByKagentInstance(api, ma):
		return harness.A2AVersions(nil), nil
	case harness.RuntimeOf(ma) == harness.RuntimeKagent && ma.Spec.Harness.Type == platformv1beta1.HarnessTypeDeclarative:
		return []string{harness.A2AVersion03}, nil
	case !harness.UsesClass(ma.Spec.Harness.Type):
		return harness.A2AVersions(nil), nil
	}
	class := &platformv1beta1.HarnessClass{}
	if err := c.Get(ctx, client.ObjectKey{Name: harness.ClassName(ma.Spec.Harness.Type)}, class); err != nil {
		if apierrors.IsNotFound(err) {
			// The harness facet reports HarnessClassNotFound; nothing runs to translate for.
			return harness.A2AVersions(nil), nil
		}
		return nil, fmt.Errorf("reading HarnessClass %s: %w", harness.ClassName(ma.Spec.Harness.Type), err)
	}
	return harness.A2AVersions(class), nil
}

// speaksBoth reports whether versions cover both A2A versions, so nothing needs translating.
func speaksBoth(versions []string) bool {
	has := map[string]bool{}
	for _, v := range versions {
		has[v] = true
	}
	return has[harness.A2AVersion10] && has[harness.A2AVersion03]
}

// agentUpstreamURL is the base URL of an agent-scoped upstream: kagent 0.10's per-agent Service,
// or the agent's own sandbox. "" while the sandbox is not up yet. Session-scoped agents and
// kagent 1.0 instances have no agent-level upstream: their sessions do.
func agentUpstreamURL(ctx context.Context, c client.Reader, api kagent.API, ma *platformv1beta1.ManagedAgent) (string, error) {
	if ma.Spec.Sandbox.SessionScoped() || servedByKagentInstance(api, ma) || isExternal(ma) {
		return "", nil
	}
	if harness.RuntimeOf(ma) == harness.RuntimeKagent {
		return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/", kagent.AgentName(ma), ma.Namespace, harness.Port), nil
	}
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(sandbox.SandboxClaimGVK)
	if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: sandbox.ClaimName(ma)}, claim); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	name, ok := sandbox.ClaimSandboxName(claim)
	if !ok {
		return "", nil
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(sandbox.SandboxGVK)
	if err := c.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: name}, live); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	fqdn, ok := sandbox.SandboxServiceFQDN(live)
	if !ok {
		return "", nil
	}
	return fmt.Sprintf("http://%s:%d/", fqdn, harness.Port), nil
}
