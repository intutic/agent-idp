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
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
)

// GatewayExtProcSessionBroker implements gatewayextproc.SessionBroker against live
// cluster state — mints exactly one AgentSession per (namespace, agentName, contextID)
// per D14, named deterministically (see sessionName) so EnsureSession is a plain
// Get-or-Create with no List/label-selector needed. Session minting is a pure
// observability side effect (see pkg/gatewayextproc's package doc): every error here is
// returned to the caller to log-and-continue-without-a-session, never to block traffic.
type GatewayExtProcSessionBroker struct {
	Client client.Client
}

func (b *GatewayExtProcSessionBroker) EnsureSession(ctx context.Context, namespace, agentName, contextID string) (string, error) {
	name := sessionName(agentName, contextID)

	existing := &platformv1alpha1.AgentSession{}
	err := b.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, existing)
	if err == nil {
		return name, nil
	}
	if !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("getting AgentSession %s/%s: %w", namespace, name, err)
	}

	ma := &platformv1alpha1.ManagedAgent{}
	if err := b.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: agentName}, ma); err != nil {
		return "", fmt.Errorf("getting ManagedAgent %s/%s: %w", namespace, agentName, err)
	}

	session := &platformv1alpha1.AgentSession{}
	session.Name = name
	session.Namespace = namespace
	session.Labels = map[string]string{
		"platform.agentidp.io/agent": agentName,
	}
	if ma.Spec.TenantRef != "" {
		session.Labels["platform.agentidp.io/tenant"] = ma.Spec.TenantRef
	}
	session.Spec.AgentRef = agentName
	session.Spec.ContextID = contextID
	if err := controllerutil.SetControllerReference(ma, session, b.Client.Scheme()); err != nil {
		return "", fmt.Errorf("setting owner reference: %w", err)
	}

	if err := b.Client.Create(ctx, session); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// Lost a create race against another concurrent request for the same
			// first-seen contextId — the loser just uses the winner's object, per this
			// type's own get-or-create contract.
			return name, nil
		}
		return "", fmt.Errorf("creating AgentSession %s/%s: %w", namespace, name, err)
	}
	return name, nil
}

// sessionName is the deterministic AgentSession name for (agentName, contextID) — bounded
// well under the 253-char K8s name limit regardless of contextID's own length (an
// arbitrary client-supplied string per the A2A spec, not necessarily a short UUID).
func sessionName(agentName, contextID string) string {
	sum := sha256.Sum256([]byte(contextID))
	return fmt.Sprintf("%s-session-%s", agentName, hex.EncodeToString(sum[:])[:12])
}
