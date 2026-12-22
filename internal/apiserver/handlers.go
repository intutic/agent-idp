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
	"net/http"
	"slices"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
)

const (
	windowDay   = 24 * time.Hour
	windowMonth = 30 * 24 * time.Hour
	// anomaliesLimit caps the anomaly rows an agent detail carries.
	anomaliesLimit = 50
)

func metav1CreateOptions() metav1.CreateOptions { return metav1.CreateOptions{} }

// Usage is one window's metered usage.
type Usage struct {
	TokensIn       int64   `json:"tokensIn"`
	TokensOut      int64   `json:"tokensOut"`
	USDCost        float64 `json:"usdCost"`
	SandboxSeconds int64   `json:"sandboxSeconds"`
	A2ACalls       int64   `json:"a2aCalls"`
	// VendorRequests and VendorBytes are a vendor-hosted model's traffic to its vendor.
	VendorRequests int64 `json:"vendorRequests"`
	VendorBytes    int64 `json:"vendorBytes"`
	// MemberReported is what member clusters reported of placed agents, by cluster: their word,
	// kept apart from the usage above, which this cluster metered.
	MemberReported []ClusterUsage `json:"memberReported,omitempty"`
}

// ClusterUsage is one member cluster's reported usage.
type ClusterUsage struct {
	Cluster        string  `json:"cluster"`
	Operator       string  `json:"operator"`
	TokensIn       int64   `json:"tokensIn"`
	TokensOut      int64   `json:"tokensOut"`
	USDCost        float64 `json:"usdCost"`
	SandboxSeconds int64   `json:"sandboxSeconds"`
	A2ACalls       int64   `json:"a2aCalls"`
	VendorRequests int64   `json:"vendorRequests"`
	VendorBytes    int64   `json:"vendorBytes"`
}

func usageOf(u metering.AgentUsage, member []metering.ClusterUsage) Usage {
	out := Usage{TokensIn: u.TokensIn, TokensOut: u.TokensOut, USDCost: u.USDCost, SandboxSeconds: u.SandboxSeconds, A2ACalls: u.A2ACalls,
		VendorRequests: u.VendorRequests, VendorBytes: u.VendorBytes}
	for _, c := range member {
		out.MemberReported = append(out.MemberReported, ClusterUsage{Cluster: c.Cluster, Operator: c.Operator, TokensIn: c.TokensIn,
			TokensOut: c.TokensOut, USDCost: c.USDCost, SandboxSeconds: c.SandboxSeconds, A2ACalls: c.A2ACalls,
			VendorRequests: c.VendorRequests, VendorBytes: c.VendorBytes})
	}
	return out
}

// AgentSummary is one agent in the list: the object's identity and phase, its card's risk
// and endpoint, and its usage.
type AgentSummary struct {
	Namespace    string                `json:"namespace"`
	Name         string                `json:"name"`
	Phase        platformv1beta1.Phase `json:"phase"`
	Ready        bool                  `json:"ready"`
	Harness      string                `json:"harness"`
	Model        string                `json:"model"`
	Sandboxed    bool                  `json:"sandboxed"`
	Tenant       string                `json:"tenant,omitempty"`
	Endpoint     string                `json:"endpoint,omitempty"`
	RiskScore    int32                 `json:"riskScore"`
	RiskFactors  []string              `json:"riskFactors,omitempty"`
	Usage24h     *Usage                `json:"usage24h,omitempty"`
	Usage30d     *Usage                `json:"usage30d,omitempty"`
	Anomalies24h *int                  `json:"anomalies24h,omitempty"`
	Created      metav1.Time           `json:"created"`
}

// AgentDetail adds the card, conditions, sessions and anomalies.
type AgentDetail struct {
	AgentSummary
	Conditions []metav1.Condition               `json:"conditions"`
	Card       *platformv1beta1.AgentCardStatus `json:"card,omitempty"`
	Sessions   []SessionSummary                 `json:"sessions"`
	Anomalies  []Anomaly                        `json:"anomalies"`
}

// SessionSummary is one AgentSession.
type SessionSummary struct {
	Namespace string                `json:"namespace"`
	Name      string                `json:"name"`
	Agent     string                `json:"agent"`
	ContextID string                `json:"contextId,omitempty"`
	Phase     platformv1beta1.Phase `json:"phase"`
	StartedAt *metav1.Time          `json:"startedAt,omitempty"`
	EndedAt   *metav1.Time          `json:"endedAt,omitempty"`
	TokensIn  int64                 `json:"tokensIn"`
	TokensOut int64                 `json:"tokensOut"`
	USDCost   string                `json:"usdCost,omitempty"`
}

// Anomaly is one detected anomaly with the numbers behind it.
type Anomaly struct {
	Metric      string    `json:"metric"`
	BucketStart time.Time `json:"bucketStart"`
	Value       float64   `json:"value"`
	Baseline    float64   `json:"baseline"`
	Std         float64   `json:"std"`
	Z           float64   `json:"z"`
	Model       string    `json:"model"`
	// Attribution is each feature's share of a multivariate model's score (Z is the score).
	Attribution map[string]float64 `json:"attribution,omitempty"`
}

// TenantSummary is one Tenant with its agents and usage.
type TenantSummary struct {
	Name       string                       `json:"name"`
	Residency  string                       `json:"residency,omitempty"`
	Isolation  string                       `json:"isolationMode,omitempty"`
	Quotas     platformv1beta1.TenantQuotas `json:"quotas"`
	Conditions []metav1.Condition           `json:"conditions"`
	Agents     int                          `json:"agents"`
	Usage24h   *Usage                       `json:"usage24h,omitempty"`
	Usage30d   *Usage                       `json:"usage30d,omitempty"`
}

// ApprovalSummary is one ApprovalRequest for the inbox.
type ApprovalSummary struct {
	Namespace string                             `json:"namespace"`
	Name      string                             `json:"name"`
	Agent     string                             `json:"agent"`
	Policy    string                             `json:"policy"`
	Phase     string                             `json:"phase"`
	Subject   platformv1beta1.ApprovalSubject    `json:"subject"`
	ExpiresAt metav1.Time                        `json:"expiresAt"`
	Decisions []platformv1beta1.ApprovalDecision `json:"decisions,omitempty"`
	Created   metav1.Time                        `json:"created"`
}

// Decision is the body of POST .../decision.
type Decision struct {
	Verdict string `json:"verdict"`
	Comment string `json:"comment,omitempty"`
}

func (s *Server) handleMe(w http.ResponseWriter, _ *http.Request, c *caller) {
	writeJSON(w, c.user)
}

// handleNamespaces lists the namespaces the caller may list ManagedAgents in: the caller's
// own namespace list when they may list namespaces, otherwise every namespace the operator
// sees for which an impersonated SelfSubjectAccessReview says yes.
func (s *Server) handleNamespaces(w http.ResponseWriter, r *http.Request, c *caller) {
	names, err := s.permittedNamespaces(r.Context(), c)
	if err != nil {
		writeKubeError(w, err)
		return
	}
	writeJSON(w, map[string]any{"namespaces": names})
}

func (s *Server) permittedNamespaces(ctx context.Context, c *caller) ([]string, error) {
	var list corev1.NamespaceList
	if err := c.client.List(ctx, &list); err == nil {
		return namespaceNames(list), nil
	} else if !apierrors.IsForbidden(err) {
		return nil, err
	}
	// The caller cannot list namespaces: ask, per namespace the operator sees, whether they
	// may list agents there.
	operator, err := client.New(s.Config, client.Options{Scheme: s.Scheme, Mapper: s.Mapper})
	if err != nil {
		return nil, err
	}
	if err := operator.List(ctx, &list); err != nil {
		return nil, err
	}
	var out []string
	for _, ns := range list.Items {
		review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: ns.Name, Verb: "list", Group: platformv1beta1.GroupVersion.Group, Resource: "managedagents",
			},
		}}
		if err := c.client.Create(ctx, review); err != nil {
			return nil, err
		}
		if review.Status.Allowed {
			out = append(out, ns.Name)
		}
	}
	slices.Sort(out)
	return out, nil
}

func namespaceNames(list corev1.NamespaceList) []string {
	out := make([]string, 0, len(list.Items))
	for _, ns := range list.Items {
		out = append(out, ns.Name)
	}
	slices.Sort(out)
	return out
}

// listAgents lists ManagedAgents as the caller: in one namespace, or across every permitted one.
func (s *Server) listAgents(ctx context.Context, c *caller, namespace string) ([]platformv1beta1.ManagedAgent, error) {
	return listAs(ctx, s, c, namespace, func(l *platformv1beta1.ManagedAgentList) []platformv1beta1.ManagedAgent { return l.Items })
}

// listAs lists one kind as the caller: in one namespace, or across every permitted one.
func listAs[T, L any, P interface {
	*L
	client.ObjectList
}](ctx context.Context, s *Server, c *caller, namespace string, items func(P) []T) ([]T, error) {
	if namespace != "" {
		list := P(new(L))
		if err := c.client.List(ctx, list, client.InNamespace(namespace)); err != nil {
			return nil, err
		}
		return items(list), nil
	}
	all := P(new(L))
	if err := c.client.List(ctx, all); err == nil {
		return items(all), nil
	} else if !apierrors.IsForbidden(err) {
		return nil, err
	}
	namespaces, err := s.permittedNamespaces(ctx, c)
	if err != nil {
		return nil, err
	}
	var out []T
	for _, ns := range namespaces {
		list := P(new(L))
		if err := c.client.List(ctx, list, client.InNamespace(ns)); err != nil {
			return nil, err
		}
		out = append(out, items(list)...)
	}
	return out, nil
}

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request, c *caller) {
	out, err := s.agentSummaries(r.Context(), c, r.URL.Query().Get("namespace"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, map[string]any{"agents": out})
}

func (s *Server) agentSummaries(ctx context.Context, c *caller, namespace string) ([]AgentSummary, error) {
	agents, err := s.listAgents(ctx, c, namespace)
	if err != nil {
		return nil, err
	}
	out := make([]AgentSummary, 0, len(agents))
	for i := range agents {
		out = append(out, s.summarize(ctx, c, &agents[i]))
	}
	slices.SortFunc(out, func(a, b AgentSummary) int {
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	return out, nil
}

// summarize joins the agent with its card (read as the caller) and its usage (released only
// because the caller could read the agent).
func (s *Server) summarize(ctx context.Context, c *caller, ma *platformv1beta1.ManagedAgent) AgentSummary {
	sum := AgentSummary{
		Namespace: ma.Namespace, Name: ma.Name, Phase: ma.Status.Phase,
		Harness: ma.Spec.Harness.Type, Model: ma.Spec.Model.Model, Sandboxed: ma.Spec.Sandbox.IsEnabled(),
		Tenant: ma.Spec.TenantRef, Created: ma.CreationTimestamp,
	}
	for _, cond := range ma.Status.Conditions {
		if cond.Type == "Ready" {
			sum.Ready = cond.Status == metav1.ConditionTrue
		}
	}
	card := &platformv1beta1.AgentCard{}
	if err := c.client.Get(ctx, client.ObjectKeyFromObject(ma), card); err == nil {
		sum.Endpoint = card.Status.Endpoint
		sum.RiskScore = card.Status.RiskScore
		sum.RiskFactors = card.Status.RiskFactors
	}
	if s.Store != nil {
		alias := litellm.KeyAlias(ma.Namespace, ma.Name)
		now := s.now()
		if u, err := s.Store.SumByAgentSince(ctx, alias, now.Add(-windowDay)); err == nil {
			member, _ := s.Store.SumMemberReportedByAgentSince(ctx, alias, now.Add(-windowDay))
			day := usageOf(u, member)
			sum.Usage24h = &day
		}
		if u, err := s.Store.SumByAgentSince(ctx, alias, now.Add(-windowMonth)); err == nil {
			member, _ := s.Store.SumMemberReportedByAgentSince(ctx, alias, now.Add(-windowMonth))
			month := usageOf(u, member)
			sum.Usage30d = &month
		}
		if n, err := s.Store.CountAnomaliesSince(ctx, alias, now.Add(-windowDay)); err == nil {
			sum.Anomalies24h = &n
		}
	}
	return sum
}

func (s *Server) handleAgent(w http.ResponseWriter, r *http.Request, c *caller) {
	detail, err := s.agentDetail(r.Context(), c, r.PathValue("namespace"), r.PathValue("name"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, detail)
}

func (s *Server) agentDetail(ctx context.Context, c *caller, namespace, name string) (*AgentDetail, error) {
	ma := &platformv1beta1.ManagedAgent{}
	if err := c.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, ma); err != nil {
		return nil, err
	}
	detail := &AgentDetail{AgentSummary: s.summarize(ctx, c, ma), Conditions: ma.Status.Conditions, Sessions: []SessionSummary{}, Anomalies: []Anomaly{}}
	card := &platformv1beta1.AgentCard{}
	if err := c.client.Get(ctx, client.ObjectKeyFromObject(ma), card); err == nil {
		detail.Card = &card.Status
	}
	sessions, err := s.listSessions(ctx, c, ma.Namespace, ma.Name)
	if err != nil && !apierrors.IsForbidden(err) {
		return nil, err
	}
	detail.Sessions = sessions
	if s.Store != nil {
		if rows, err := s.Store.ListAnomaliesSince(ctx, litellm.KeyAlias(ma.Namespace, ma.Name), s.now().Add(-windowMonth), anomaliesLimit); err == nil {
			for _, a := range rows {
				detail.Anomalies = append(detail.Anomalies, Anomaly{Metric: a.Metric, BucketStart: a.BucketStart, Value: a.Value, Baseline: a.Baseline, Std: a.Std, Z: a.Z, Model: a.Model, Attribution: a.Attribution})
			}
		}
	}
	return detail, nil
}

func (s *Server) listSessions(ctx context.Context, c *caller, namespace, agent string) ([]SessionSummary, error) {
	var list platformv1beta1.AgentSessionList
	if err := c.client.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	out := []SessionSummary{}
	for i := range list.Items {
		as := &list.Items[i]
		if agent != "" && as.Spec.AgentRef != agent {
			continue
		}
		out = append(out, sessionSummary(as))
	}
	slices.SortFunc(out, func(a, b SessionSummary) int {
		switch {
		case a.StartedAt == nil || b.StartedAt == nil:
			return strings.Compare(b.Name, a.Name)
		default:
			return b.StartedAt.Compare(a.StartedAt.Time)
		}
	})
	return out, nil
}

func sessionSummary(as *platformv1beta1.AgentSession) SessionSummary {
	sum := SessionSummary{
		Namespace: as.Namespace, Name: as.Name, Agent: as.Spec.AgentRef, ContextID: as.Spec.ContextID, Phase: as.Status.Phase,
		StartedAt: as.Status.StartedAt, EndedAt: as.Status.EndedAt, TokensIn: as.Status.Usage.TokensIn, TokensOut: as.Status.Usage.TokensOut,
	}
	if as.Status.Usage.USDCost != nil {
		sum.USDCost = as.Status.Usage.USDCost.String()
	}
	return sum
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request, c *caller) {
	sessions, err := s.sessions(r.Context(), c, r.URL.Query().Get("namespace"), r.URL.Query().Get("agent"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, map[string]any{"sessions": sessions})
}

func (s *Server) sessions(ctx context.Context, c *caller, namespace, agent string) ([]SessionSummary, error) {
	if namespace == "" {
		return nil, &requestError{status: http.StatusBadRequest, msg: "namespace is required"}
	}
	return s.listSessions(ctx, c, namespace, agent)
}

// handleTenants lists Tenants as the caller; each carries the count of the caller's visible
// agents that name it and the tenant's usage (its LiteLLM team is the tenant name).
func (s *Server) handleTenants(w http.ResponseWriter, r *http.Request, c *caller) {
	out, err := s.tenants(r.Context(), c)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, map[string]any{"tenants": out})
}

func (s *Server) tenants(ctx context.Context, c *caller) ([]TenantSummary, error) {
	var list platformv1beta1.TenantList
	if err := c.client.List(ctx, &list); err != nil {
		return nil, err
	}
	agents, err := s.listAgents(ctx, c, "")
	if err != nil && !apierrors.IsForbidden(err) {
		return nil, err
	}
	counts := map[string]int{}
	for i := range agents {
		counts[agents[i].Spec.TenantRef]++
	}
	out := make([]TenantSummary, 0, len(list.Items))
	now := s.now()
	for i := range list.Items {
		t := &list.Items[i]
		sum := TenantSummary{Name: t.Name, Residency: t.Spec.Residency, Isolation: t.Spec.IsolationMode, Quotas: t.Spec.Quotas, Conditions: t.Status.Conditions, Agents: counts[t.Name]}
		if s.Store != nil {
			if u, err := s.Store.SumByTenantSince(ctx, t.Name, now.Add(-windowDay)); err == nil {
				member, _ := s.Store.SumMemberReportedByTenantSince(ctx, t.Name, now.Add(-windowDay))
				day := usageOf(u, member)
				sum.Usage24h = &day
			}
			if u, err := s.Store.SumByTenantSince(ctx, t.Name, now.Add(-windowMonth)); err == nil {
				member, _ := s.Store.SumMemberReportedByTenantSince(ctx, t.Name, now.Add(-windowMonth))
				month := usageOf(u, member)
				sum.Usage30d = &month
			}
		}
		out = append(out, sum)
	}
	slices.SortFunc(out, func(a, b TenantSummary) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// handleApprovals is the inbox: ApprovalRequests the caller may list, optionally one
// namespace and one phase (Pending by default; "all" for every phase).
func (s *Server) handleApprovals(w http.ResponseWriter, r *http.Request, c *caller) {
	out, err := s.approvals(r.Context(), c, r.URL.Query().Get("namespace"), r.URL.Query().Get("phase"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, map[string]any{"approvals": out})
}

func (s *Server) approvals(ctx context.Context, c *caller, namespace, phase string) ([]ApprovalSummary, error) {
	if phase == "" {
		phase = platformv1beta1.ApprovalPhasePending
	}
	var items []platformv1beta1.ApprovalRequest
	var list platformv1beta1.ApprovalRequestList
	switch {
	case namespace != "":
		if err := c.client.List(ctx, &list, client.InNamespace(namespace)); err != nil {
			return nil, err
		}
		items = list.Items
	default:
		if err := c.client.List(ctx, &list); err == nil {
			items = list.Items
		} else if !apierrors.IsForbidden(err) {
			return nil, err
		} else {
			namespaces, err := s.permittedNamespaces(ctx, c)
			if err != nil {
				return nil, err
			}
			for _, ns := range namespaces {
				var l platformv1beta1.ApprovalRequestList
				if err := c.client.List(ctx, &l, client.InNamespace(ns)); err != nil {
					if apierrors.IsForbidden(err) {
						continue
					}
					return nil, err
				}
				items = append(items, l.Items...)
			}
		}
	}
	out := make([]ApprovalSummary, 0, len(items))
	for i := range items {
		if phase != "all" && items[i].Status.Phase != phase {
			continue
		}
		out = append(out, approvalSummary(&items[i]))
	}
	slices.SortFunc(out, func(a, b ApprovalSummary) int { return b.Created.Compare(a.Created.Time) })
	return out, nil
}

func approvalSummary(ar *platformv1beta1.ApprovalRequest) ApprovalSummary {
	return ApprovalSummary{
		Namespace: ar.Namespace, Name: ar.Name, Agent: ar.Spec.AgentRef, Policy: ar.Spec.PolicyRef, Phase: ar.Status.Phase,
		Subject: ar.Spec.Subject, ExpiresAt: ar.Spec.ExpiresAt, Decisions: ar.Status.Decisions, Created: ar.CreationTimestamp,
	}
}

// handleDecision records the caller's verdict on an ApprovalRequest — an impersonated status
// update, so M18's approver Role (approvalrequests/status update) is what admits it, and the
// decision is attributed to the authenticated user, never to a name the client chose.
func (s *Server) handleDecision(w http.ResponseWriter, r *http.Request, c *caller) {
	var d Decision
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&d); err != nil {
		writeError(w, http.StatusBadRequest, "decoding the decision: "+err.Error())
		return
	}
	out, err := s.decide(r.Context(), c, client.ObjectKey{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}, d)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, out)
}

func (s *Server) decide(ctx context.Context, c *caller, key client.ObjectKey, d Decision) (*ApprovalSummary, error) {
	if d.Verdict != "Approve" && d.Verdict != "Deny" {
		return nil, &requestError{status: http.StatusBadRequest, msg: `verdict must be "Approve" or "Deny"`}
	}
	ar := &platformv1beta1.ApprovalRequest{}
	if err := c.client.Get(ctx, key, ar); err != nil {
		return nil, err
	}
	if ar.Status.Phase != platformv1beta1.ApprovalPhasePending {
		return nil, &requestError{status: http.StatusConflict, msg: "the request is " + ar.Status.Phase + ", not Pending"}
	}
	for _, prior := range ar.Status.Decisions {
		if prior.By == c.user.Name {
			return nil, &requestError{status: http.StatusConflict, msg: "you have already decided this request"}
		}
	}
	ar.Status.Decisions = append(ar.Status.Decisions, platformv1beta1.ApprovalDecision{
		By: c.user.Name, Verdict: d.Verdict, DecidedAt: metav1.NewTime(s.now()), Comment: d.Comment,
	})
	if err := c.client.Status().Update(ctx, ar); err != nil {
		return nil, err
	}
	out := approvalSummary(ar)
	return &out, nil
}
