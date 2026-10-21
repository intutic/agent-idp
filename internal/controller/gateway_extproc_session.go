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
	"log"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gatewayextproc"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/sessionrouter"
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

func (b *GatewayExtProcSessionBroker) EnsureSession(ctx context.Context, namespace, agentName, contextID string, caller gatewayextproc.Caller) (string, error) {
	name := sessionName(agentName, contextID)

	existing := &platformv1beta1.AgentSession{}
	err := b.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, existing)
	if err == nil {
		return name, ownedBy(existing, caller)
	}
	if !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("getting AgentSession %s/%s: %w", namespace, name, err)
	}

	ma := &platformv1beta1.ManagedAgent{}
	if err := b.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: agentName}, ma); err != nil {
		return "", fmt.Errorf("getting ManagedAgent %s/%s: %w", namespace, agentName, err)
	}

	session := &platformv1beta1.AgentSession{}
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
	if !caller.IsZero() {
		session.Spec.Caller = &platformv1beta1.AgentSessionCaller{Issuer: caller.Issuer, Subject: caller.Subject}
	}
	if err := controllerutil.SetControllerReference(ma, session, b.Client.Scheme()); err != nil {
		return "", fmt.Errorf("setting owner reference: %w", err)
	}

	if err := b.Client.Create(ctx, session); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// Lost a create race against another concurrent request for the same
			// first-seen contextId — the loser uses the winner's object, per this type's own
			// get-or-create contract, if it is the same caller's.
			if err := b.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, existing); err != nil {
				return "", fmt.Errorf("getting AgentSession %s/%s: %w", namespace, name, err)
			}
			return name, ownedBy(existing, caller)
		}
		return "", fmt.Errorf("creating AgentSession %s/%s: %w", namespace, name, err)
	}
	return name, nil
}

// CheckCaller answers gatewayextproc.ErrOtherCaller when session was opened by someone other
// than caller.
func (b *GatewayExtProcSessionBroker) CheckCaller(ctx context.Context, namespace, session string, caller gatewayextproc.Caller) error {
	s := &platformv1beta1.AgentSession{}
	if err := b.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: session}, s); err != nil {
		return client.IgnoreNotFound(err) // the router answers for a session that does not exist
	}
	return ownedBy(s, caller)
}

// ownedBy refuses caller a session another caller opened. A session opened without a caller, or
// a request without one, has no identity to compare and is not refused.
func ownedBy(s *platformv1beta1.AgentSession, caller gatewayextproc.Caller) error {
	owner := s.Spec.Caller
	if owner == nil || caller.IsZero() || (owner.Issuer == caller.Issuer && owner.Subject == caller.Subject) {
		return nil
	}
	return gatewayextproc.ErrOtherCaller
}

// sessionName is the deterministic AgentSession name for (agentName, contextID) — bounded
// well under the 253-char K8s name limit regardless of contextID's own length (an
// arbitrary client-supplied string per the A2A spec, not necessarily a short UUID).
func sessionName(agentName, contextID string) string {
	sum := sha256.Sum256([]byte(contextID))
	return fmt.Sprintf("%s-session-%s", agentName, hex.EncodeToString(sum[:])[:12])
}

// GatewayExtProcSessionEndpointResolver is the session router's (pkg/sessionrouter, M5b)
// view of an AgentSession: where its own sandbox answers, whether it is over, and why not
// yet otherwise. Read-only, uncached, one Get per request — the same posture as the broker.
type GatewayExtProcSessionEndpointResolver struct {
	Client client.Client
	// Kagent is the kagent API the agents run on: kagent 0.10's own A2A server speaks 0.3 only,
	// and a kagent 1.0 instance is reached through the router's bridge.
	Kagent kagent.API
}

// ResolveAgent reports where an agent routed to the router whole (an upstream that speaks one A2A
// version) runs, and the versions it answers. A missing agent is a Target with no Agent.
func (r *GatewayExtProcSessionEndpointResolver) ResolveAgent(ctx context.Context, namespace, name string) (sessionrouter.Target, error) {
	ma := &platformv1beta1.ManagedAgent{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, ma); err != nil {
		if apierrors.IsNotFound(err) {
			return sessionrouter.Target{}, nil
		}
		return sessionrouter.Target{}, err
	}
	versions, err := a2aUpstreamVersions(ctx, r.Client, r.Kagent, ma)
	if err != nil {
		return sessionrouter.Target{}, err
	}
	endpoint, err := agentUpstreamURL(ctx, r.Client, r.Kagent, ma)
	if err != nil {
		return sessionrouter.Target{}, err
	}
	target := sessionrouter.Target{Agent: ma.Name, Endpoint: endpoint, Versions: versions}
	if endpoint == "" {
		target.Reason = "the agent's harness has no endpoint yet"
	}
	return target, nil
}

// Resolve reports the session's current target. A missing session is not an error: the
// router turns it into a not-ready wait (the broker creates sessions milliseconds before
// the first request reaches the router), bounded by its own budget.
func (r *GatewayExtProcSessionEndpointResolver) Resolve(ctx context.Context, namespace, sessionName string) (sessionrouter.Target, error) {
	var session platformv1beta1.AgentSession
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: sessionName}, &session); err != nil {
		if apierrors.IsNotFound(err) {
			return sessionrouter.Target{Reason: "AgentSession " + namespace + "/" + sessionName + " not found yet"}, nil
		}
		return sessionrouter.Target{}, err
	}
	target := sessionrouter.Target{
		Endpoint: session.Status.Endpoint, Ended: session.Status.EndedAt != nil,
		Agent: session.Spec.AgentRef, Namespace: namespace, ContextID: session.Spec.ContextID,
	}
	if session.Status.KagentInstanceID == "" && session.Status.Endpoint != "" {
		// A per-session sandbox speaks what its agent's class declares.
		ma := &platformv1beta1.ManagedAgent{}
		if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: session.Spec.AgentRef}, ma); err == nil {
			if target.Versions, err = a2aUpstreamVersions(ctx, r.Client, r.Kagent, ma); err != nil {
				return sessionrouter.Target{}, err
			}
		} else if !apierrors.IsNotFound(err) {
			return sessionrouter.Target{}, err
		}
	}
	condType := platformv1beta1.ConditionSandboxReady
	if session.Status.KagentInstanceID != "" {
		// A kagent 1.0 conversation: the router bridges JSON-RPC to gRPC against the instance.
		target.Kind, target.InstanceID = sessionrouter.TargetA2AGRPC, session.Status.KagentInstanceID
		condType = platformv1beta1.ConditionHarnessReady
		if ref := session.Status.LiteLLMKeySecretRef; ref != "" {
			// The session's own LiteLLM key rides along as the A2A bearer (see
			// AgentSessionStatus.LiteLLMKeySecretRef). The ext-proc's ClusterRole grants
			// `get` on Secrets for exactly this read — a documented widening.
			secret := &corev1.Secret{}
			if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref}, secret); err != nil {
				return sessionrouter.Target{}, fmt.Errorf("reading session key Secret %s/%s: %w", namespace, ref, err)
			}
			target.BearerToken = string(secret.Data[kagent.APIKeySecretKey])
		}
	}
	if session.Status.KagentInstanceID == "" && apimeta.FindStatusCondition(session.Status.Conditions, condType) == nil {
		// A kagent 1.0 session that has no instance yet (or never will while its agent's provider
		// is denied) reports on HarnessReady.
		condType = platformv1beta1.ConditionHarnessReady
	}
	if c := apimeta.FindStatusCondition(session.Status.Conditions, condType); c != nil {
		target.Reason = c.Reason
		if c.Message != "" {
			target.Reason += ": " + c.Message
		}
	} else if target.Endpoint == "" {
		target.Reason = "session has no runtime yet (is the agent sandbox.scope=session, or on kagent v1?)"
	}
	return target, nil
}

// GatewayExtProcSessionActivityRecorder is the session router's sessionrouter.ActivityRecorder:
// it stamps platform.agentidp.io/last-activity on the AgentSession a routed turn belongs to, and
// AgentSessionReconciler anchors the claim's idle TTL on that stamp (sessionTTLAnchor). Stamps
// are throttled per session (Throttle, default activityStampThrottle) — the TTL is minutes, so a
// stamp a minute old is as good as a fresh one and a chatty session does not turn into a write
// per turn. The patch is metadata-only under a merge patch; a failure is logged and never fails
// the request.
type GatewayExtProcSessionActivityRecorder struct {
	Client   client.Client
	Throttle time.Duration
	// Now is overridable for tests.
	Now func() time.Time

	mu   sync.Mutex
	last map[string]time.Time
}

// activityStampThrottle is the default minimum gap between two stamps of one session.
const activityStampThrottle = 60 * time.Second

// Touch implements sessionrouter.ActivityRecorder.
func (r *GatewayExtProcSessionActivityRecorder) Touch(ctx context.Context, namespace, session string) {
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	throttle := r.Throttle
	if throttle <= 0 {
		throttle = activityStampThrottle
	}
	key := namespace + "/" + session
	r.mu.Lock()
	if r.last == nil {
		r.last = map[string]time.Time{}
	}
	if t, ok := r.last[key]; ok && now.Sub(t) < throttle {
		r.mu.Unlock()
		return
	}
	r.last[key] = now
	r.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	patch := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q}}}`,
		platformv1beta1.AnnotationLastActivity, now.UTC().Format(time.RFC3339))
	obj := &platformv1beta1.AgentSession{}
	obj.Namespace, obj.Name = namespace, session
	if err := r.Client.Patch(ctx, obj, client.RawPatch(types.MergePatchType, patch)); err != nil {
		log.Printf("sessionrouter: stamping last-activity on AgentSession %s: %v", key, err)
		r.mu.Lock()
		delete(r.last, key) // let the next turn retry rather than wait out the throttle
		r.mu.Unlock()
	}
}
