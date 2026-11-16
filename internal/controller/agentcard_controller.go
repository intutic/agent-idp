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
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/agentcard"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/providerrouter"
	"k8s.io/utils/ptr"
)

// AgentCard condition taxonomy (M22), local to this controller like ToolBinding's.
const (
	conditionAgentCardProjected = "Projected"
	reasonAgentCardRefreshed    = "Refreshed"
	reasonAgentCardPartialData  = "PartialData"
	reasonAgentCardNotFound     = "AgentNotFound"
)

// agentCardRefreshInterval is the projection's polling period. Cards are read-side
// aggregates of many object kinds plus metering; polling keeps that fan-out off the
// ManagedAgent hot path and avoids watching every kind the projection reads. The one kind
// that is watched is the ManagedAgent itself: its status carries the endpoint the discovery
// document's `url` is (pkg/agentcard.ToA2A), and a card served without it is refused by
// agentgateway ("agent card missing URL"), so the projection must follow GatewayReady
// promptly rather than up to a minute later — found live in M15 once Substrate made the
// cluster slower.
const agentCardRefreshInterval = 60 * time.Second

// riskVelocityWindow is the trailing spend window RiskScore compares against the ceiling.
const riskVelocityWindow = 24 * time.Hour

// AgentCardUsageStore is the subset of *metering.Store the projection reads.
type AgentCardUsageStore interface {
	SumByAgent(ctx context.Context, agent string) (metering.AgentUsage, error)
	SumByAgentSince(ctx context.Context, agent string, since time.Time) (metering.AgentUsage, error)
	CountAnomaliesSince(ctx context.Context, agent string, since time.Time) (int, error)
}

// AgentCardReconciler projects one ManagedAgent's live state into its AgentCard's status
// (M22). It never creates cards — ManagedAgentReconciler does, owning them, so exactly one
// card exists per agent and deleting the agent garbage-collects it.
type AgentCardReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// UsageStore is nil-able: without metering the card still projects everything else and
	// reports Projected=True/PartialData, omitting cost and risk velocity.
	UsageStore AgentCardUsageStore
	// Now is overridable for tests.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=agentcards,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=agentcards/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=workspaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=guardrailpolicies;modelroutes;providerpolicies;telemetrypolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=toolbindings;memorybindings;agentworkflows,verbs=get;list;watch

// Reconcile refreshes card's projection and requeues after agentCardRefreshInterval.
func (r *AgentCardReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	card := &platformv1beta1.AgentCard{}
	if err := r.Get(ctx, req.NamespacedName, card); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	now := r.now()

	ma := &platformv1beta1.ManagedAgent{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: card.Namespace, Name: card.Spec.AgentRef}, ma); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		// Keep the last projection: a card outliving its agent (only possible for a card
		// created by hand — owned cards are garbage-collected) is still a useful record.
		setCondition(&card.Status.Conditions, card.Generation, conditionAgentCardProjected, metav1.ConditionFalse,
			reasonAgentCardNotFound, fmt.Sprintf("ManagedAgent %q not found", card.Spec.AgentRef))
		card.Status.LastRefreshed = &metav1.Time{Time: now}
		if err := r.Status().Update(ctx, card); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: agentCardRefreshInterval}, nil
	}

	status, gaps, err := r.project(ctx, ma, now)
	if err != nil {
		return ctrl.Result{}, err
	}
	status.Conditions = card.Status.Conditions
	if isExternal(ma) && !isModelClient(ma) {
		remote, fetched, err := r.refreshRemote(ctx, ma, card.Status.Remote, now)
		status.Remote = remote
		switch {
		case err != nil:
			setCondition(&status.Conditions, card.Generation, conditionRemoteCardFetched, metav1.ConditionFalse, reasonRemoteCardFailed, err.Error())
		case fetched:
			setCondition(&status.Conditions, card.Generation, conditionRemoteCardFetched, metav1.ConditionTrue, reasonRemoteCardFetched, "")
		}
	} else {
		apimeta.RemoveStatusCondition(&status.Conditions, conditionRemoteCardFetched)
	}
	if len(gaps) > 0 {
		setCondition(&status.Conditions, card.Generation, conditionAgentCardProjected, metav1.ConditionTrue,
			reasonAgentCardPartialData, strings.Join(gaps, "; "))
	} else {
		setCondition(&status.Conditions, card.Generation, conditionAgentCardProjected, metav1.ConditionTrue,
			reasonAgentCardRefreshed, "")
	}
	card.Status = status
	if err := r.Status().Update(ctx, card); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: agentCardRefreshInterval}, nil
}

// project builds ma's card status. gaps lists data that could not be read without the
// projection being wrong (only metering today); err is reserved for API-server failures,
// which fail the reconcile rather than publishing a card missing whole sections.
func (r *AgentCardReconciler) project(ctx context.Context, ma *platformv1beta1.ManagedAgent, now time.Time) (platformv1beta1.AgentCardStatus, []string, error) {
	st := platformv1beta1.AgentCardStatus{
		Purpose:         ma.Spec.Purpose,
		Endpoint:        ma.Status.Endpoint,
		AgentGeneration: ma.Generation,
		CurrentState:    ma.Status.Phase,
		LastRefreshed:   &metav1.Time{Time: now},
	}
	var err error

	if st.Owner, err = r.owner(ctx, ma); err != nil {
		return st, nil, err
	}
	if st.Capabilities, err = r.capabilities(ctx, ma); err != nil {
		return st, nil, err
	}
	if st.MemoryBindings, err = r.memoryBindings(ctx, ma); err != nil {
		return st, nil, err
	}
	if st.Dependencies, err = r.dependencies(ctx, ma); err != nil {
		return st, nil, err
	}

	gp, err := getOptional(ctx, r.Client, ma.Namespace, ma.Spec.Guardrails.PolicyRef, &platformv1beta1.GuardrailPolicy{})
	if err != nil {
		return st, nil, err
	}
	providers, providerPolicy, err := r.modelProviders(ctx, ma)
	if err != nil {
		return st, nil, err
	}
	telemetry, err := r.telemetryPolicy(ctx, ma)
	if err != nil {
		return st, nil, err
	}
	st.Policies = platformv1beta1.AgentCardPolicies{Provider: providerPolicy, Telemetry: telemetry}
	if gp != nil {
		st.Policies.Guardrail = gp.Name
	}
	st.PermissionsSummary = permissions(ma, gp, providers)

	risk := agentcard.RiskInputs{
		Sandboxed:          st.PermissionsSummary.Sandboxed,
		GuardrailPolicy:    gp != nil,
		EgressDefaultAllow: st.PermissionsSummary.EgressDefault == "allow",
		DLPOff:             st.PermissionsSummary.DLP == dlpCoverageNone,
		PromptInjectionOff: !st.PermissionsSummary.PromptInjection,
		PRCProvider: slices.ContainsFunc(providers, func(p string) bool {
			return providerrouter.DefaultJurisdictions[p] == providerrouter.JurisdictionPRC
		}),
		OffPlatform: isExternal(ma),
	}
	if c := ma.Spec.Guardrails.CostCeilingUSD; c != nil {
		ceiling := c.AsApproximateFloat64()
		risk.CostCeilingUSD = &ceiling
	}

	var gaps []string
	if r.UsageStore == nil {
		gaps = append(gaps, "metering not configured: cost and spend velocity omitted")
	} else {
		alias := litellm.KeyAlias(ma.Namespace, ma.Name)
		total, totalErr := r.UsageStore.SumByAgent(ctx, alias)
		trailing, trailingErr := r.UsageStore.SumByAgentSince(ctx, alias, now.Add(-riskVelocityWindow))
		anomalies, anomaliesErr := r.UsageStore.CountAnomaliesSince(ctx, alias, now.Add(-riskVelocityWindow))
		if err := errors.Join(totalErr, trailingErr, anomaliesErr); err != nil {
			gaps = append(gaps, fmt.Sprintf("metering unreachable: cost, spend velocity and anomalies omitted (%v)", err))
		} else {
			st.CostToDateUSD = microUSD(total.USDCost)
			risk.TrailingUSD = &trailing.USDCost
			risk.RecentAnomalies = anomalies
		}
	}
	st.RiskScore, st.RiskFactors = agentcard.RiskScore(risk)
	return st, gaps, nil
}

func (r *AgentCardReconciler) owner(ctx context.Context, ma *platformv1beta1.ManagedAgent) (platformv1beta1.AgentCardOwner, error) {
	owner := platformv1beta1.AgentCardOwner{Tenant: ma.Spec.TenantRef}
	var workspaces platformv1beta1.WorkspaceList
	if err := r.List(ctx, &workspaces, client.InNamespace(ma.Namespace)); err != nil {
		return owner, err
	}
	// Same rule as the ManagedAgent defaulting webhook's tenant inference: only an
	// unambiguous (single) Workspace binding identifies the namespace's owner.
	if len(workspaces.Items) == 1 {
		owner.Workspace = workspaces.Items[0].Name
		if owner.Tenant == "" {
			owner.Tenant = workspaces.Items[0].Spec.TenantRef
		}
	}
	return owner, nil
}

// capabilities lists every tool the agent declares, plus any ToolBinding naming the agent
// that no declared tool references (a binding brokers access even before the agent lists it).
func (r *AgentCardReconciler) capabilities(ctx context.Context, ma *platformv1beta1.ManagedAgent) ([]platformv1beta1.AgentCardCapability, error) {
	var bindings platformv1beta1.ToolBindingList
	if err := r.List(ctx, &bindings, client.InNamespace(ma.Namespace)); err != nil {
		return nil, err
	}
	byName := map[string]*platformv1beta1.ToolBinding{}
	for i := range bindings.Items {
		if bindings.Items[i].Spec.AgentRef == ma.Name {
			byName[bindings.Items[i].Name] = &bindings.Items[i]
		}
	}

	var out []platformv1beta1.AgentCardCapability
	referenced := map[string]bool{}
	for _, t := range ma.Spec.Tools {
		c := platformv1beta1.AgentCardCapability{Name: t.Name, Kind: t.Kind, ToolNames: t.ToolNames, ToolBindingRef: t.ToolBindingRef, Bound: true}
		if t.ToolBindingRef != "" {
			referenced[t.ToolBindingRef] = true
			tb, ok := byName[t.ToolBindingRef]
			c.Bound = ok && conditionTrue(tb.Status.Conditions, conditionToolBindingBound)
			if ok {
				c.CredentialSource = tb.Spec.CredentialSource
				if len(c.ToolNames) == 0 && tb.Spec.ToolRef.Kind == platformv1beta1.ToolKindUTCP {
					// A UTCP provider's tools are what its manual declares (row 7).
					c.ToolNames = tb.Status.Tools
				}
			}
		}
		out = append(out, c)
	}
	for name, tb := range byName {
		if referenced[name] {
			continue
		}
		c := platformv1beta1.AgentCardCapability{
			Name: tb.Spec.ToolRef.Name, Kind: tb.Spec.ToolRef.Kind, ToolBindingRef: name,
			CredentialSource: tb.Spec.CredentialSource, Bound: conditionTrue(tb.Status.Conditions, conditionToolBindingBound),
		}
		if tb.Spec.ToolRef.Kind == platformv1beta1.ToolKindUTCP {
			c.ToolNames = tb.Status.Tools
		}
		out = append(out, c)
	}
	slices.SortStableFunc(out[len(ma.Spec.Tools):], func(a, b platformv1beta1.AgentCardCapability) int {
		return strings.Compare(a.ToolBindingRef, b.ToolBindingRef)
	})
	return out, nil
}

func (r *AgentCardReconciler) memoryBindings(ctx context.Context, ma *platformv1beta1.ManagedAgent) ([]platformv1beta1.AgentCardMemory, error) {
	var list platformv1beta1.MemoryBindingList
	if err := r.List(ctx, &list, client.InNamespace(ma.Namespace)); err != nil {
		return nil, err
	}
	var out []platformv1beta1.AgentCardMemory
	for _, mb := range list.Items {
		if mb.Spec.AgentRef != ma.Name {
			continue
		}
		out = append(out, platformv1beta1.AgentCardMemory{
			Name: mb.Name, Scope: mb.Spec.Scope, MemoryClass: mb.Spec.MemoryClassRef,
			Ready: conditionTrue(mb.Status.Conditions, platformv1beta1.ConditionReady),
		})
	}
	slices.SortFunc(out, func(a, b platformv1beta1.AgentCardMemory) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// dependencies reads AgentWorkflow step edges: for each step this agent runs, every step it
// depends on contributes that step's agent. Edges are the only reliable dependency source
// in v1 — traffic-inferred dependencies are deliberately not guessed.
func (r *AgentCardReconciler) dependencies(ctx context.Context, ma *platformv1beta1.ManagedAgent) ([]platformv1beta1.AgentCardDependency, error) {
	var list platformv1beta1.AgentWorkflowList
	if err := r.List(ctx, &list, client.InNamespace(ma.Namespace)); err != nil {
		return nil, err
	}
	var out []platformv1beta1.AgentCardDependency
	for _, wf := range list.Items {
		stepAgent := map[string]string{}
		for _, s := range wf.Spec.Steps {
			stepAgent[s.Name] = s.AgentRef
		}
		for _, s := range wf.Spec.Steps {
			if s.AgentRef != ma.Name {
				continue
			}
			for _, dep := range s.Dependencies {
				if upstream := stepAgent[dep]; upstream != "" {
					out = append(out, platformv1beta1.AgentCardDependency{AgentRef: upstream, Workflow: wf.Name, Step: s.Name})
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b platformv1beta1.AgentCardDependency) int {
		return strings.Compare(a.Workflow+"/"+a.Step+"/"+a.AgentRef, b.Workflow+"/"+b.Step+"/"+b.AgentRef)
	})
	return slices.Compact(out), nil
}

// modelProviders returns the providers the agent may call and, when it routes through a
// ModelRoute, that route's ProviderPolicy name.
func (r *AgentCardReconciler) modelProviders(ctx context.Context, ma *platformv1beta1.ManagedAgent) ([]string, string, error) {
	if ref := ma.Spec.Model.ModelRouteRef; ref != "" {
		mr, err := getOptional(ctx, r.Client, ma.Namespace, ref, &platformv1beta1.ModelRoute{})
		if err != nil || mr == nil {
			return nil, "", err
		}
		return mr.Spec.Preference, mr.Spec.ProviderPolicyRef, nil
	}
	if ma.Spec.Model.Provider != "" {
		return []string{ma.Spec.Model.Provider}, "", nil
	}
	return nil, "", nil
}

// telemetryPolicy mirrors TelemetryReconciler.resolve's precedence: explicit ref, else the
// namespace default, else none.
func (r *AgentCardReconciler) telemetryPolicy(ctx context.Context, ma *platformv1beta1.ManagedAgent) (string, error) {
	if ref := ma.Spec.Telemetry.PolicyRef; ref != "" {
		tp, err := getOptional(ctx, r.Client, ma.Namespace, ref, &platformv1beta1.TelemetryPolicy{})
		if err != nil || tp == nil {
			return "", err
		}
		return tp.Name, nil
	}
	var list platformv1beta1.TelemetryPolicyList
	if err := r.List(ctx, &list, client.InNamespace(ma.Namespace)); err != nil {
		return "", err
	}
	for _, tp := range list.Items {
		if tp.Spec.Default {
			return tp.Name, nil
		}
	}
	return "", nil
}

// DLP coverage values for AgentCardPermissions.DLP.
const (
	dlpCoverageNone       = "none"
	dlpCoverageSecrets    = "secrets"
	dlpCoveragePII        = "pii"
	dlpCoverageSecretsPII = "secrets+pii"
)

// permissions summarizes declared controls. Without a GuardrailPolicy nothing configures
// egress, DLP, or prompt-injection scanning for the agent, so those read as open/off — the
// ManagedAgent's inline dlp enum alone selects a provider but no policy for it to enforce
// (GuardrailReconciler reports NoPolicyRef in exactly that case).
func permissions(ma *platformv1beta1.ManagedAgent, gp *platformv1beta1.GuardrailPolicy, providers []string) platformv1beta1.AgentCardPermissions {
	p := platformv1beta1.AgentCardPermissions{
		Sandboxed:      ma.Spec.Sandbox.IsEnabled(),
		EgressDefault:  "allow",
		EgressAllow:    slices.Clone(ma.Spec.Guardrails.EgressAllowlist),
		DLP:            dlpCoverageNone,
		ModelProviders: providers,
	}
	if gp == nil {
		return p
	}
	p.EgressDefault = gp.Spec.Egress.DefaultPolicy
	if p.EgressDefault == "" {
		p.EgressDefault = "deny" // the CRD default; unset only on objects read before defaulting
	}
	for _, a := range gp.Spec.Egress.Allow {
		if !slices.Contains(p.EgressAllow, a) {
			p.EgressAllow = append(p.EgressAllow, a)
		}
	}
	if ma.Spec.Guardrails.DLP != guardrailDisabledValue {
		secrets := ptr.Deref(gp.Spec.DLP.Secrets, true) // nil means true
		switch {
		case secrets && gp.Spec.DLP.PII:
			p.DLP = dlpCoverageSecretsPII
		case secrets:
			p.DLP = dlpCoverageSecrets
		case gp.Spec.DLP.PII:
			p.DLP = dlpCoveragePII
		}
	}
	p.PromptInjection = gp.Spec.PromptInjection.Enabled
	if isExternal(ma) {
		// The policy's egress rules bind what the platform runs; an External agent reaches
		// whatever it likes from wherever it runs.
		p.EgressDefault, p.EgressAllow = "allow", nil
	}
	return p
}

// getOptional fetches name into obj, returning nil (not an error) when name is empty or the
// object does not exist.
func getOptional[T client.Object](ctx context.Context, c client.Client, namespace, name string, obj T) (T, error) {
	var zero T
	if name == "" {
		return zero, nil
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return zero, nil
		}
		return zero, err
	}
	return obj, nil
}

// microUSD renders usd as an exact micro-dollar Quantity — the precision the card promises to
// match metering sums at.
func microUSD(usd float64) *resource.Quantity {
	return resource.NewScaledQuantity(int64(math.Round(usd*1e6)), resource.Micro)
}

func (r *AgentCardReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// SetupWithManager sets up the controller with the Manager.
func (r *AgentCardReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.AgentCard{}).
		Named("agentcard").
		Watches(&platformv1beta1.ManagedAgent{}, handler.EnqueueRequestsFromMapFunc(r.cardsForAgent)).
		Complete(r)
}

// cardsForAgent enqueues every AgentCard in the agent's namespace that projects it, so a
// status change on the agent (its endpoint above all) re-projects without waiting for the
// polling period.
func (r *AgentCardReconciler) cardsForAgent(ctx context.Context, obj client.Object) []reconcile.Request {
	var cards platformv1beta1.AgentCardList
	if err := r.List(ctx, &cards, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range cards.Items {
		if cards.Items[i].Spec.AgentRef == obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&cards.Items[i])})
		}
	}
	return requests
}
