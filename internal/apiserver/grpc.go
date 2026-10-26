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

package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/platformpb"
	"github.com/intutic/agent-idp/pkg/platformpb/platformpbconnect"
)

// grpcHandler is the PlatformService over gRPC, gRPC-Web and Connect. Authentication runs as
// net/http middleware (Connect interceptors do not see every protocol's handler), and its
// outcome — the caller or the reason there is none — rides the context, so each method
// answers a missing token with a protocol-correct Unauthenticated rather than a bare 401.
func (s *Server) grpcHandler() (string, http.Handler) {
	path, h := platformpbconnect.NewPlatformServiceHandler(&platformService{s: s})
	return path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := s.callerFor(r)
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, callerResult{c, err})))
	})
}

type callerKey struct{}

type callerResult struct {
	caller *caller
	err    error
}

func callerFrom(ctx context.Context) (*caller, error) {
	res, _ := ctx.Value(callerKey{}).(callerResult)
	if res.err != nil {
		return nil, connectError(res.err)
	}
	if res.caller == nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("no caller"))
	}
	return res.caller, nil
}

// connectError maps a core method's error onto a Connect code: the API's own statuses and the
// impersonated Kubernetes ones alike.
func connectError(err error) error {
	status := http.StatusBadGateway
	var re *requestError
	var se *apierrors.StatusError
	switch {
	case errors.As(err, &re):
		status = re.status
	case errors.As(err, &se) && se.ErrStatus.Code != 0:
		status = int(se.ErrStatus.Code)
	}
	code := connect.CodeUnavailable
	switch status {
	case http.StatusBadRequest:
		code = connect.CodeInvalidArgument
	case http.StatusUnauthorized:
		code = connect.CodeUnauthenticated
	case http.StatusForbidden:
		code = connect.CodePermissionDenied
	case http.StatusNotFound:
		code = connect.CodeNotFound
	case http.StatusConflict:
		code = connect.CodeFailedPrecondition
	case http.StatusInternalServerError:
		code = connect.CodeInternal
	}
	return connect.NewError(code, err)
}

type platformService struct{ s *Server }

var _ platformpbconnect.PlatformServiceHandler = (*platformService)(nil)

func (p *platformService) GetMe(ctx context.Context, _ *connect.Request[platformpb.GetMeRequest]) (*connect.Response[platformpb.User], error) {
	c, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	u := &platformpb.User{Username: c.user.Name, Uid: c.user.UID, Groups: c.user.Groups}
	if len(c.user.Extra) > 0 {
		u.Extra = map[string]*platformpb.StringList{}
		for k, v := range c.user.Extra {
			u.Extra[k] = &platformpb.StringList{Values: v}
		}
	}
	return connect.NewResponse(u), nil
}

func (p *platformService) ListNamespaces(ctx context.Context, _ *connect.Request[platformpb.ListNamespacesRequest]) (*connect.Response[platformpb.ListNamespacesResponse], error) {
	c, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	names, err := p.s.permittedNamespaces(ctx, c)
	if err != nil {
		return nil, connectError(err)
	}
	return connect.NewResponse(&platformpb.ListNamespacesResponse{Namespaces: names}), nil
}

func (p *platformService) ListAgents(ctx context.Context, req *connect.Request[platformpb.ListAgentsRequest]) (*connect.Response[platformpb.ListAgentsResponse], error) {
	c, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	agents, err := p.s.agentSummaries(ctx, c, req.Msg.GetNamespace())
	if err != nil {
		return nil, connectError(err)
	}
	out := &platformpb.ListAgentsResponse{}
	for i := range agents {
		out.Agents = append(out.Agents, agentPB(&agents[i]))
	}
	return connect.NewResponse(out), nil
}

func (p *platformService) GetAgent(ctx context.Context, req *connect.Request[platformpb.GetAgentRequest]) (*connect.Response[platformpb.AgentDetail], error) {
	c, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	d, err := p.s.agentDetail(ctx, c, req.Msg.GetNamespace(), req.Msg.GetName())
	if err != nil {
		return nil, connectError(err)
	}
	out := &platformpb.AgentDetail{Summary: agentPB(&d.AgentSummary), Conditions: conditionsPB(d.Conditions)}
	if d.Card != nil {
		if out.Card, err = structOf(d.Card); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	for i := range d.Sessions {
		out.Sessions = append(out.Sessions, sessionPB(&d.Sessions[i]))
	}
	for _, a := range d.Anomalies {
		out.Anomalies = append(out.Anomalies, &platformpb.Anomaly{
			Metric: a.Metric, BucketStart: timestamppb.New(a.BucketStart), Value: a.Value, Baseline: a.Baseline, Std: a.Std, Z: a.Z, Model: a.Model,
			Attribution: a.Attribution,
		})
	}
	return connect.NewResponse(out), nil
}

func (p *platformService) ListSessions(ctx context.Context, req *connect.Request[platformpb.ListSessionsRequest]) (*connect.Response[platformpb.ListSessionsResponse], error) {
	c, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	sessions, err := p.s.sessions(ctx, c, req.Msg.GetNamespace(), req.Msg.GetAgent())
	if err != nil {
		return nil, connectError(err)
	}
	out := &platformpb.ListSessionsResponse{}
	for i := range sessions {
		out.Sessions = append(out.Sessions, sessionPB(&sessions[i]))
	}
	return connect.NewResponse(out), nil
}

func (p *platformService) ListTenants(ctx context.Context, _ *connect.Request[platformpb.ListTenantsRequest]) (*connect.Response[platformpb.ListTenantsResponse], error) {
	c, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	tenants, err := p.s.tenants(ctx, c)
	if err != nil {
		return nil, connectError(err)
	}
	out := &platformpb.ListTenantsResponse{}
	for _, t := range tenants {
		q := &platformpb.TenantQuotas{MaxAgents: t.Quotas.MaxAgents, MaxGpus: t.Quotas.MaxGPUs}
		if t.Quotas.MaxUSDPerDay != nil {
			q.MaxUsdPerDay = t.Quotas.MaxUSDPerDay.String()
		}
		out.Tenants = append(out.Tenants, &platformpb.Tenant{
			Name: t.Name, Residency: t.Residency, IsolationMode: t.Isolation, Quotas: q, Conditions: conditionsPB(t.Conditions),
			Agents: int32(t.Agents), Usage_24H: usagePB(t.Usage24h), Usage_30D: usagePB(t.Usage30d),
		})
	}
	return connect.NewResponse(out), nil
}

func (p *platformService) ListApprovals(ctx context.Context, req *connect.Request[platformpb.ListApprovalsRequest]) (*connect.Response[platformpb.ListApprovalsResponse], error) {
	c, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	approvals, err := p.s.approvals(ctx, c, req.Msg.GetNamespace(), req.Msg.GetPhase())
	if err != nil {
		return nil, connectError(err)
	}
	out := &platformpb.ListApprovalsResponse{}
	for i := range approvals {
		out.Approvals = append(out.Approvals, approvalPB(&approvals[i]))
	}
	return connect.NewResponse(out), nil
}

func (p *platformService) DecideApproval(ctx context.Context, req *connect.Request[platformpb.DecideApprovalRequest]) (*connect.Response[platformpb.Approval], error) {
	c, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	key := client.ObjectKey{Namespace: req.Msg.GetNamespace(), Name: req.Msg.GetName()}
	out, err := p.s.decide(ctx, c, key, Decision{Verdict: req.Msg.GetVerdict(), Comment: req.Msg.GetComment()})
	if err != nil {
		return nil, connectError(err)
	}
	return connect.NewResponse(approvalPB(out)), nil
}

// WatchApprovals is an impersonated watch: the kube-apiserver checks the caller's own watch
// permission on approvalrequests in the namespace, and the watch's initial ADDED events are
// the current inbox. It ends when the caller hangs up or the apiserver closes the watch (the
// caller re-watches, as with kubectl get -w).
func (p *platformService) WatchApprovals(ctx context.Context, req *connect.Request[platformpb.WatchApprovalsRequest], stream *connect.ServerStream[platformpb.ApprovalEvent]) error {
	c, err := callerFrom(ctx)
	if err != nil {
		return err
	}
	if req.Msg.GetNamespace() == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("namespace is required"))
	}
	w, err := c.client.Watch(ctx, &platformv1beta1.ApprovalRequestList{}, client.InNamespace(req.Msg.GetNamespace()))
	if err != nil {
		return connectError(err)
	}
	defer w.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-w.ResultChan():
			if !ok {
				return nil
			}
			if ev.Type == watch.Error {
				return connectError(apierrors.FromObject(ev.Object))
			}
			ar, ok := ev.Object.(*platformv1beta1.ApprovalRequest)
			if !ok {
				continue
			}
			sum := approvalSummary(ar)
			if err := stream.Send(&platformpb.ApprovalEvent{Type: eventTypePB(ev.Type), Approval: approvalPB(&sum)}); err != nil {
				return err
			}
		}
	}
}

func eventTypePB(t watch.EventType) platformpb.ApprovalEvent_Type {
	switch t {
	case watch.Added:
		return platformpb.ApprovalEvent_TYPE_ADDED
	case watch.Modified:
		return platformpb.ApprovalEvent_TYPE_MODIFIED
	case watch.Deleted:
		return platformpb.ApprovalEvent_TYPE_DELETED
	}
	return platformpb.ApprovalEvent_TYPE_UNSPECIFIED
}

func agentPB(a *AgentSummary) *platformpb.AgentSummary {
	out := &platformpb.AgentSummary{
		Namespace: a.Namespace, Name: a.Name, Phase: string(a.Phase), Ready: a.Ready, Harness: a.Harness, Model: a.Model,
		Sandboxed: a.Sandboxed, Tenant: a.Tenant, Endpoint: a.Endpoint, RiskScore: a.RiskScore, RiskFactors: a.RiskFactors,
		Usage_24H: usagePB(a.Usage24h), Usage_30D: usagePB(a.Usage30d), Created: timePB(&a.Created),
	}
	if a.Anomalies24h != nil {
		n := int32(*a.Anomalies24h)
		out.Anomalies_24H = &n
	}
	return out
}

func usagePB(u *Usage) *platformpb.Usage {
	if u == nil {
		return nil
	}
	out := &platformpb.Usage{TokensIn: u.TokensIn, TokensOut: u.TokensOut, UsdCost: u.USDCost, SandboxSeconds: u.SandboxSeconds, A2ACalls: u.A2ACalls,
		VendorRequests: u.VendorRequests, VendorBytes: u.VendorBytes}
	for _, c := range u.MemberReported {
		out.MemberReported = append(out.MemberReported, &platformpb.ClusterUsage{Cluster: c.Cluster, Operator: c.Operator, TokensIn: c.TokensIn,
			TokensOut: c.TokensOut, UsdCost: c.USDCost, SandboxSeconds: c.SandboxSeconds, A2ACalls: c.A2ACalls,
			VendorRequests: c.VendorRequests, VendorBytes: c.VendorBytes})
	}
	return out
}

func sessionPB(s *SessionSummary) *platformpb.Session {
	return &platformpb.Session{
		Namespace: s.Namespace, Name: s.Name, Agent: s.Agent, ContextId: s.ContextID, Phase: string(s.Phase),
		StartedAt: timePB(s.StartedAt), EndedAt: timePB(s.EndedAt), TokensIn: s.TokensIn, TokensOut: s.TokensOut, UsdCost: s.USDCost,
	}
}

func approvalPB(a *ApprovalSummary) *platformpb.Approval {
	subject := &platformpb.ApprovalSubject{
		Kind: a.Subject.Kind, Tool: a.Subject.Tool, WorkflowRef: a.Subject.WorkflowRef, Step: a.Subject.Step,
		RiskClasses: a.Subject.RiskClasses, Summary: a.Subject.Summary,
	}
	if a.Subject.EstimatedUSD != nil {
		subject.EstimatedUsd = a.Subject.EstimatedUSD.String()
	}
	out := &platformpb.Approval{
		Namespace: a.Namespace, Name: a.Name, Agent: a.Agent, Policy: a.Policy, Phase: a.Phase, Subject: subject,
		ExpiresAt: timePB(&a.ExpiresAt), Created: timePB(&a.Created),
	}
	for _, d := range a.Decisions {
		out.Decisions = append(out.Decisions, &platformpb.ApprovalDecision{By: d.By, Verdict: d.Verdict, DecidedAt: timePB(&d.DecidedAt), Comment: d.Comment})
	}
	return out
}

func conditionsPB(conds []metav1.Condition) []*platformpb.Condition {
	out := make([]*platformpb.Condition, 0, len(conds))
	for i := range conds {
		c := &conds[i]
		out = append(out, &platformpb.Condition{
			Type: c.Type, Status: string(c.Status), Reason: c.Reason, Message: c.Message, LastTransitionTime: timePB(&c.LastTransitionTime),
		})
	}
	return out
}

func timePB(t *metav1.Time) *timestamppb.Timestamp {
	if t == nil || t.IsZero() {
		return nil
	}
	return timestamppb.New(t.Time)
}

// structOf carries a nested Kubernetes status (the AgentCard's) as its own JSON.
func structOf(v any) (*structpb.Struct, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := &structpb.Struct{}
	return out, out.UnmarshalJSON(raw)
}

func (p *platformService) CreateSession(ctx context.Context, req *connect.Request[platformpb.CreateSessionRequest]) (*connect.Response[platformpb.Session], error) {
	c, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	out, err := p.s.createSession(ctx, c, req.Msg.GetNamespace(), req.Msg.GetAgent(), req.Msg.GetContextId())
	if err != nil {
		return nil, connectError(err)
	}
	return connect.NewResponse(sessionPB(out)), nil
}

func (p *platformService) SendMessage(ctx context.Context, req *connect.Request[platformpb.SendMessageRequest], stream *connect.ServerStream[platformpb.TaskEvent]) error {
	c, err := callerFrom(ctx)
	if err != nil {
		return err
	}
	var data map[string]any
	if req.Msg.GetData() != nil {
		data = req.Msg.GetData().AsMap()
	}
	err = p.s.sendMessage(ctx, c, req.Msg.GetNamespace(), req.Msg.GetSession(), req.Msg.GetText(), req.Msg.GetTaskId(), data, func(ev TaskEvent) error {
		return stream.Send(&platformpb.TaskEvent{TaskId: ev.TaskID, State: ev.State, Kind: ev.Kind, Text: ev.Text, Seq: ev.Seq, Final: ev.Final,
			Metadata: structPB(ev.Metadata)})
	})
	if err != nil {
		return connectError(err)
	}
	return nil
}

func (p *platformService) GetTask(ctx context.Context, req *connect.Request[platformpb.TaskRequest]) (*connect.Response[platformpb.Task], error) {
	return p.task(ctx, req.Msg, "tasks/get")
}

func (p *platformService) CancelTask(ctx context.Context, req *connect.Request[platformpb.TaskRequest]) (*connect.Response[platformpb.Task], error) {
	return p.task(ctx, req.Msg, "tasks/cancel")
}

func (p *platformService) task(ctx context.Context, msg *platformpb.TaskRequest, method string) (*connect.Response[platformpb.Task], error) {
	c, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	t, err := p.s.taskCall(ctx, c, msg.GetNamespace(), msg.GetSession(), method, msg.GetTaskId())
	if err != nil {
		return nil, connectError(err)
	}
	return connect.NewResponse(&platformpb.Task{Id: t.ID, State: t.State, Text: t.Text, Metadata: structPB(t.Metadata)}), nil
}

func (p *platformService) EndSession(ctx context.Context, req *connect.Request[platformpb.SessionRequest]) (*connect.Response[platformpb.Session], error) {
	c, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	out, err := p.s.endSession(ctx, c, req.Msg.GetNamespace(), req.Msg.GetSession())
	if err != nil {
		return nil, connectError(err)
	}
	return connect.NewResponse(sessionPB(out)), nil
}

func (p *platformService) GetSessionUsage(ctx context.Context, req *connect.Request[platformpb.SessionRequest]) (*connect.Response[platformpb.SessionUsage], error) {
	c, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	u, err := p.s.sessionUsage(ctx, c, req.Msg.GetNamespace(), req.Msg.GetSession())
	if err != nil {
		return nil, connectError(err)
	}
	return connect.NewResponse(&platformpb.SessionUsage{Namespace: u.Namespace, Session: u.Session, Model: u.Model, TokensIn: u.TokensIn,
		TokensOut: u.TokensOut, UsdCost: u.USDCost, SandboxSeconds: u.SandboxSeconds, A2ACalls: u.A2ACalls}), nil
}

// structPB is m as a Struct, or nil (a value Struct cannot hold is dropped).
func structPB(m map[string]any) *structpb.Struct {
	if len(m) == 0 {
		return nil
	}
	s, err := structpb.NewStruct(m)
	if err != nil {
		return nil
	}
	return s
}
