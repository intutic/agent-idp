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
	"log/slog"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// FieldManager owns the connector's part of its RuntimeConnector's status (runtimes,
// activeTasks, lastHeartbeat, the Registered condition): applied server-side under its own
// manager, it never touches the operator's (observedGeneration, Ready).
const FieldManager = "agentidp-runtime-connector"

// ConditionRegistered is the condition the connector reports: the product accepted its runtimes.
const ConditionRegistered = "Registered"

// heartbeatEvery bounds how often a heartbeat alone writes the status.
const heartbeatEvery = time.Minute

// Status writes the connector's part of its RuntimeConnector's status, a write only when
// something changed (a heartbeat at most once a minute).
type Status struct {
	Client    client.Client
	Namespace string
	Name      string
	Log       *slog.Logger
	Clock     func() time.Time

	mu         sync.Mutex
	runtimes   []platformv1beta1.ConnectorRuntimeStatus
	registered metav1.ConditionStatus
	reason     string
	message    string
	since      time.Time
	active     int
	beat       time.Time
	// beatWritten is the heartbeat time the status last carried: a heartbeat writes when it
	// has none yet or it is a minute old, whatever else wrote the status since.
	beatWritten time.Time
}

func (s *Status) now() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}
	return time.Now()
}

// Registered reports the runtimes the product registered, or why it refused them.
func (s *Status) Registered(ctx context.Context, runtimes []platformv1beta1.ConnectorRuntimeStatus, err error) {
	s.mu.Lock()
	st, reason, msg := metav1.ConditionTrue, "Registered", ""
	if err != nil {
		st, reason, msg = metav1.ConditionFalse, "RegisterFailed", err.Error()
	} else {
		s.runtimes = runtimes
	}
	if st != s.registered {
		s.since = s.now()
	}
	changed := st != s.registered || reason != s.reason || msg != s.message
	s.registered, s.reason, s.message = st, reason, msg
	s.mu.Unlock()
	if changed {
		s.write(ctx)
	}
}

// Heartbeat reports the product acknowledged a heartbeat.
func (s *Status) Heartbeat(ctx context.Context) {
	s.mu.Lock()
	s.beat = s.now()
	due := s.beatWritten.IsZero() || s.beat.Sub(s.beatWritten) >= heartbeatEvery
	s.mu.Unlock()
	if due {
		s.write(ctx)
	}
}

// Active reports how many tasks run.
func (s *Status) Active(ctx context.Context, n int) {
	s.mu.Lock()
	changed := n != s.active
	s.active = n
	s.mu.Unlock()
	if changed {
		s.write(ctx)
	}
}

func (s *Status) write(ctx context.Context) {
	s.mu.Lock()
	status := map[string]any{"activeTasks": int64(s.active)}
	if len(s.runtimes) > 0 {
		rts := make([]any, 0, len(s.runtimes))
		for _, r := range s.runtimes {
			rts = append(rts, map[string]any{"name": r.Name, "id": r.ID})
		}
		status["runtimes"] = rts
	}
	if !s.beat.IsZero() {
		status["lastHeartbeat"] = s.beat.UTC().Format(time.RFC3339)
	}
	if s.registered != "" {
		status["conditions"] = []any{map[string]any{
			"type": ConditionRegistered, "status": string(s.registered), "reason": s.reason, "message": s.message,
			"lastTransitionTime": s.since.UTC().Format(time.RFC3339),
		}}
	}
	beat := s.beat
	s.mu.Unlock()

	u := &unstructured.Unstructured{Object: map[string]any{"status": status}}
	u.SetAPIVersion(platformv1beta1.SchemeGroupVersion.String())
	u.SetKind("RuntimeConnector")
	u.SetNamespace(s.Namespace)
	u.SetName(s.Name)
	//nolint:staticcheck // client.Apply on unstructured: see internal/controller/ssa.go.
	err := s.Client.Status().Patch(ctx, u, client.Apply, client.FieldOwner(FieldManager), client.ForceOwnership)
	if err == nil && !beat.IsZero() {
		s.mu.Lock()
		s.beatWritten = beat
		s.mu.Unlock()
	}
	if err != nil && s.Log != nil && !apierrors.IsNotFound(err) {
		s.Log.Warn("writing the RuntimeConnector status", "err", err)
	}
}

// SessionUsage reads a conversation's metered usage from its AgentSession: zero before the
// gateway has minted it.
func SessionUsage(ctx context.Context, c client.Client, namespace, agent, contextID string) (platformv1beta1.AgentSessionUsage, error) {
	s := &platformv1beta1.AgentSession{}
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: platformv1beta1.AgentSessionName(agent, contextID)}, s)
	if apierrors.IsNotFound(err) {
		return platformv1beta1.AgentSessionUsage{}, nil
	}
	return s.Status.Usage, err
}
