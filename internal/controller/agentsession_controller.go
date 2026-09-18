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
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/metering"
)

// sessionMeteringRequeueInterval is the M9 plan's "60s heartbeat": how often a live
// AgentSession's status.usage is re-rolled-up from Postgres. Matches this codebase's
// established self-polling pattern (see modelArtifactRequeueInterval/modelPoolRequeueInterval)
// rather than any push-based trigger — there is no watch on usage_events, since it isn't a
// Kubernetes object.
const sessionMeteringRequeueInterval = 60 * time.Second

// UsageStore is the subset of *metering.Store the session-metering reconciler needs —
// narrowed to an interface so tests can inject a fake instead of a real Postgres instance.
type UsageStore interface {
	SumBySession(ctx context.Context, session string) (metering.AgentUsage, error)
}

// AgentSessionReconciler is the M9 "session-metering" controller: it rolls Postgres
// usage_events sums up onto AgentSession.status.usage on a heartbeat, per the plan's D4.
//
// M15's gateway session broker (pkg/gatewayextproc) is what actually creates AgentSession
// objects — this reconciler predates that by several milestones and was real and fully
// wired the whole time, just with nothing to reconcile until M15 landed. M16/D17 switches
// its rollup from SumByAgent (every session on one agent showing identical, whole-agent
// totals — a real, now-fixed gap) to SumBySession, keyed on the session object's own Name:
// the exact string pkg/gatewayextproc.EnsureSession sets as the X-AgentIDP-Session header
// value, and per pkg/metering/mapper.go's attrKeySessionID doc, the same string that ends
// up in usage_events.session once guardian/LiteLLM/OTel carry it through.
type AgentSessionReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// UsageStore is nil-able: a missing/unreachable usage-events store degrades this
	// reconciler to a no-op requeue loop rather than a crash, matching the "operator starts
	// degraded, not crashed, on missing upstreams" convention used for third-party CRDs
	// elsewhere in this codebase (see ManagedAgentReconciler's discovery-gated watches).
	UsageStore UsageStore
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=agentsessions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=agentsessions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=agentsessions/finalizers,verbs=update

func (r *AgentSessionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var session platformv1alpha1.AgentSession
	if err := r.Get(ctx, req.NamespacedName, &session); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !session.DeletionTimestamp.IsZero() {
		// No finalizer: this reconciler owns no external resources, only a status rollup
		// derived from Postgres — nothing to tear down.
		return ctrl.Result{}, nil
	}

	if session.Status.EndedAt != nil {
		// Terminal: one last rollup already happened on the reconcile that observed
		// EndedAt being set (by whatever future component ends sessions — out of scope
		// here); don't keep heartbeating a session that's already over.
		return ctrl.Result{}, nil
	}

	if r.UsageStore == nil {
		return ctrl.Result{RequeueAfter: sessionMeteringRequeueInterval}, nil
	}

	usage, err := r.UsageStore.SumBySession(ctx, session.Name)
	if err != nil {
		return ctrl.Result{}, err
	}

	session.Status.Usage = agentSessionUsageFrom(usage)
	if err := r.Status().Update(ctx, &session); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: sessionMeteringRequeueInterval}, nil
}

func agentSessionUsageFrom(u metering.AgentUsage) platformv1alpha1.AgentSessionUsage {
	out := platformv1alpha1.AgentSessionUsage{
		TokensIn:       u.TokensIn,
		TokensOut:      u.TokensOut,
		SandboxSeconds: u.SandboxSeconds,
	}
	// resource.Quantity has no float constructor; NewMilliQuantity(cost * 1000) gives three
	// decimal places of USD precision (tenths of a cent) — enough for a token-cost sum
	// without the binary-float noise a direct string conversion of the float would carry.
	cost := resource.NewMilliQuantity(int64(u.USDCost*1000), resource.DecimalSI)
	out.USDCost = cost
	if !u.LastEventTime.IsZero() {
		t := metav1.NewTime(u.LastEventTime)
		out.LastEventTime = &t
	}
	return out
}

// SetupWithManager sets up the controller with the Manager.
func (r *AgentSessionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.AgentSession{}).
		Named("agentsession").
		Complete(r)
}
