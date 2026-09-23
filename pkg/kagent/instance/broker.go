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

// Package instance brokers kagent 1.0 AgentInstances (item 3 of
// docs/roadmap/trigger-gated-evaluation.md, S6). Under kagent.dev/v1alpha3 an agent is not
// invokable until a client has called AgentInstanceService.CreateAgentInstance for an
// (AgentTemplate, Harness) pair; the instance then carries the A2A context_id, so an instance
// IS a conversation. That maps one-to-one onto this platform's AgentSession — the operator's
// AgentSessionReconciler creates one instance per session through this package and the
// session router (pkg/sessionrouter) speaks A2A to it.
//
// Everything goes over the kagent controller's single gRPC port with the caller's identity in
// the x-user-id metadata (kagent's unsecure auth mode): instances are scoped to their
// creator, so the broker and the router must present the same principal.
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

	"github.com/intutic/agent-idp/pkg/kagent/instancepb"
)

// PrincipalHeader is the gRPC metadata key kagent's unsecure auth mode reads the caller from.
const PrincipalHeader = "x-user-id"

// DefaultPrincipal is the identity the platform creates instances under when none is set.
const DefaultPrincipal = "agentidp-operator"

// State is the subset of kagent's instance state the reconciler acts on.
type State string

const (
	StateCreating State = "Creating"
	StateReady    State = "Ready"
	StateFailed   State = "Failed"
	StateGone     State = "Gone" // deleted, deleting, or unknown to kagent
	StateOther    State = "Other"
)

// Instance is what the broker reports about one AgentInstance.
type Instance struct {
	ID        string
	ContextID string
	State     State
	// Failure is kagent's failure message when State is Failed.
	Failure string
}

// Broker is the AgentSession reconciler's view of kagent's instance lifecycle.
type Broker interface {
	// Create makes (or, for an idempotent requestID, re-reads) the instance running template
	// under harness in namespace. NotReady is returned while kagent has no successful revision
	// for the pair yet — the caller retries.
	Create(ctx context.Context, namespace, harness, template, requestID string) (Instance, error)
	Get(ctx context.Context, id string) (Instance, error)
	Delete(ctx context.Context, id string) error
}

// ErrNotReady is Create's answer while the template has no successful revision (kagent
// returns FailedPrecondition).
var ErrNotReady = errors.New("agent template has no ready revision yet")

// GRPCBroker talks to kagent-controller's AgentInstanceService. The connection is dialed
// lazily on first use so an operator without kagent v1 never touches the network.
type GRPCBroker struct {
	// Endpoint is host:port, or a grpc:// URL as kagent.ControllerGRPCEndpoint renders it.
	Endpoint string
	// Principal is the x-user-id every call carries; empty means DefaultPrincipal.
	Principal string

	mu     sync.Mutex
	conn   *grpc.ClientConn
	client instancepb.AgentInstanceServiceClient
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

func (b *GRPCBroker) dial() (instancepb.AgentInstanceServiceClient, error) {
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
	b.client = instancepb.NewAgentInstanceServiceClient(conn)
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

func (b *GRPCBroker) Create(ctx context.Context, namespace, harness, template, requestID string) (Instance, error) {
	c, err := b.dial()
	if err != nil {
		return Instance{}, err
	}
	resp, err := c.CreateAgentInstance(b.ctx(ctx), &instancepb.CreateAgentInstanceRequest{
		Harness:       &instancepb.ResourceReference{Namespace: namespace, Name: harness},
		AgentTemplate: &instancepb.ResourceReference{Namespace: namespace, Name: template},
		RequestId:     requestID,
	})
	if err != nil {
		if status.Code(err) == codes.FailedPrecondition {
			return Instance{}, fmt.Errorf("%w: %s", ErrNotReady, status.Convert(err).Message())
		}
		return Instance{}, fmt.Errorf("CreateAgentInstance(%s/%s, %s): %w", namespace, template, harness, err)
	}
	return fromProto(resp.GetAgentInstance()), nil
}

func (b *GRPCBroker) Get(ctx context.Context, id string) (Instance, error) {
	c, err := b.dial()
	if err != nil {
		return Instance{}, err
	}
	resp, err := c.GetAgentInstance(b.ctx(ctx), &instancepb.GetAgentInstanceRequest{AgentInstanceId: id})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return Instance{ID: id, State: StateGone}, nil
		}
		return Instance{}, fmt.Errorf("GetAgentInstance(%s): %w", id, err)
	}
	return fromProto(resp.GetAgentInstance()), nil
}

func (b *GRPCBroker) Delete(ctx context.Context, id string) error {
	c, err := b.dial()
	if err != nil {
		return err
	}
	_, err = c.DeleteAgentInstance(b.ctx(ctx), &instancepb.DeleteAgentInstanceRequest{AgentInstanceId: id})
	if err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("DeleteAgentInstance(%s): %w", id, err)
	}
	return nil
}

func fromProto(in *instancepb.AgentInstance) Instance {
	if in == nil {
		return Instance{State: StateGone}
	}
	out := Instance{ID: in.GetId(), ContextID: in.GetContextId()}
	switch in.GetState() {
	case instancepb.AgentInstanceState_AGENT_INSTANCE_STATE_CREATING:
		out.State = StateCreating
	case instancepb.AgentInstanceState_AGENT_INSTANCE_STATE_READY:
		out.State = StateReady
	case instancepb.AgentInstanceState_AGENT_INSTANCE_STATE_FAILED:
		out.State = StateFailed
		if f := in.GetFailure(); f != nil {
			out.Failure = f.GetMessage()
		}
	case instancepb.AgentInstanceState_AGENT_INSTANCE_STATE_DELETING, instancepb.AgentInstanceState_AGENT_INSTANCE_STATE_DELETED:
		out.State = StateGone
	default:
		out.State = StateOther
	}
	return out
}
