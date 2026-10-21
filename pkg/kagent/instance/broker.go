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

// Package instance brokers kagent 1.0 Sessions, one per conversation. A kagent Session runs one
// Agent's prepared runtime revision as a Substrate actor, and its id IS the A2A contextId. That
// maps one-to-one onto this platform's AgentSession: the operator's AgentSessionReconciler creates
// one Session per AgentSession through SessionService (kagent.api.v1, from 1.0.0-alpha16; it
// replaced AgentInstanceService, which kagent removed in alpha5), and the session router
// (pkg/sessionrouter) speaks A2A to it, naming the Agent as the request's tenant.
//
// Everything goes over the kagent controller's single gRPC port with the caller's identity in
// the x-user-id metadata (kagent's insecure auth mode): sessions are scoped to their creator, so
// the broker and the router must present the same principal.
package instance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/intutic/agent-idp/pkg/kagent/sessionpb"
)

// PrincipalHeader is the gRPC metadata key kagent's unsecure auth mode reads the caller from.
const PrincipalHeader = "x-user-id"

// DefaultPrincipal is the identity the platform creates instances under when none is set.
const DefaultPrincipal = "agentidp-operator"

// State is the subset of kagent's session state the reconciler acts on.
type State string

const (
	StateCreating State = "Creating"
	StateReady    State = "Ready"
	StateFailed   State = "Failed"
	StateGone     State = "Gone" // deleted, deleting, or unknown to kagent
	StateOther    State = "Other"
)

// Instance is what the broker reports about one kagent Session.
type Instance struct {
	ID        string
	ContextID string
	State     State
	// Failure is kagent's failure message when State is Failed.
	Failure string
}

// Broker is the AgentSession reconciler's view of kagent's instance lifecycle.
type Broker interface {
	// Create makes (or, for an idempotent requestID, re-reads) a Session of the Agent named agent
	// in namespace. ErrNotReady is returned while the Agent has no successful revision yet; the
	// caller retries.
	Create(ctx context.Context, namespace, agent, requestID string) (Instance, error)
	Get(ctx context.Context, id string) (Instance, error)
	Delete(ctx context.Context, id string) error
}

// ErrNotReady is Create's answer while the Agent has no successful revision (kagent returns
// FailedPrecondition).
var ErrNotReady = errors.New("agent has no ready revision yet")

// GRPCBroker talks to kagent-controller's SessionService. The connection is dialed
// lazily on first use so an operator without kagent v1 never touches the network.
type GRPCBroker struct {
	// Endpoint is host:port, or a grpc:// URL as kagent.ControllerGRPCEndpoint renders it.
	Endpoint string
	// Principal is the x-user-id every call carries; empty means DefaultPrincipal.
	Principal string

	mu     sync.Mutex
	conn   *grpc.ClientConn
	client sessionpb.SessionServiceClient
}

// Target strips a grpc:// scheme and returns a dialable host:port.
func Target(endpoint string) string {
	return strings.TrimPrefix(strings.TrimPrefix(endpoint, "grpc://"), "dns:///")
}

func (b *GRPCBroker) principal() string {
	if b.Principal != "" {
		return b.Principal
	}
	return DefaultPrincipal
}

func (b *GRPCBroker) ctx(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, PrincipalHeader, b.principal())
}

func (b *GRPCBroker) dial() (sessionpb.SessionServiceClient, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.client != nil {
		return b.client, nil
	}
	conn, err := grpc.NewClient(Target(b.Endpoint), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("dialing kagent controller %q: %w", b.Endpoint, err)
	}
	b.conn = conn
	b.client = sessionpb.NewSessionServiceClient(conn)
	return b.client, nil
}

// Close releases the connection.
func (b *GRPCBroker) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conn == nil {
		return nil
	}
	err := b.conn.Close()
	b.conn, b.client = nil, nil
	return err
}

func (b *GRPCBroker) Create(ctx context.Context, namespace, agent, requestID string) (Instance, error) {
	c, err := b.dial()
	if err != nil {
		return Instance{}, err
	}
	resp, err := c.CreateSession(b.ctx(ctx), &sessionpb.CreateSessionRequest{
		Agent:     &sessionpb.ResourceReference{Namespace: namespace, Name: agent},
		RequestId: requestID,
	})
	if err != nil {
		if status.Code(err) == codes.FailedPrecondition {
			return Instance{}, fmt.Errorf("%w: %s", ErrNotReady, status.Convert(err).Message())
		}
		return Instance{}, fmt.Errorf("CreateSession(%s/%s): %w", namespace, agent, err)
	}
	return fromProto(resp.GetSession()), nil
}

func (b *GRPCBroker) Get(ctx context.Context, id string) (Instance, error) {
	c, err := b.dial()
	if err != nil {
		return Instance{}, err
	}
	resp, err := c.GetSession(b.ctx(ctx), &sessionpb.GetSessionRequest{SessionId: id})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return Instance{ID: id, State: StateGone}, nil
		}
		return Instance{}, fmt.Errorf("GetSession(%s): %w", id, err)
	}
	return fromProto(resp.GetSession()), nil
}

func (b *GRPCBroker) Delete(ctx context.Context, id string) error {
	c, err := b.dial()
	if err != nil {
		return err
	}
	_, err = c.DeleteSession(b.ctx(ctx), &sessionpb.DeleteSessionRequest{SessionId: id})
	if err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("DeleteSession(%s): %w", id, err)
	}
	return nil
}

// fromProto maps a kagent Session. An idle Session stays READY (kagent's automatic quiescence
// suspends only the actor, which Substrate's ingress resumes on the next A2A call); SUSPENDED is
// an explicit suspend, which needs an explicit resume this platform never issues.
func fromProto(in *sessionpb.Session) Instance {
	if in == nil {
		return Instance{State: StateGone}
	}
	out := Instance{ID: in.GetId(), ContextID: in.GetContextId()}
	if out.ContextID == "" {
		out.ContextID = in.GetId() // the Session's id is its A2A contextId
	}
	switch in.GetState() {
	case sessionpb.RuntimeState_RUNTIME_STATE_CREATING:
		out.State = StateCreating
	case sessionpb.RuntimeState_RUNTIME_STATE_READY:
		out.State = StateReady
	case sessionpb.RuntimeState_RUNTIME_STATE_FAILED:
		out.State = StateFailed
		if f := in.GetFailure(); f != nil {
			out.Failure = f.GetMessage()
		}
	case sessionpb.RuntimeState_RUNTIME_STATE_DELETING, sessionpb.RuntimeState_RUNTIME_STATE_DELETED:
		out.State = StateGone
	default:
		out.State = StateOther
	}
	return out
}
