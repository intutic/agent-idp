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
	"time"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/kagent/instance"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/sandboxclass"
)

// kagentInstanceFinalizer holds an AgentSession until its kagent 1.0 Session is deleted:
// unlike a SandboxClaim, an instance is state in kagent's database, not a Kubernetes object an
// ownerRef could collect.
const kagentInstanceFinalizer = "platform.agentidp.io/kagent-instance"

// kagentInstanceAbandonGrace is how long a session in a namespace that is being deleted keeps
// asking kagent to delete an instance kagent refuses to delete before the finalizer lets go.
// kagent refuses (Aborted: "lifecycle operation ... is pending") when an earlier operation on
// the instance never completed — found when kagent's controller lost its leader lease mid-run —
// and with the namespace going, the AgentTemplate, Harness and WorkerPool that operation needs
// go too, so it never will. Holding the finalizer would hold the namespace forever.
const kagentInstanceAbandonGrace = 10 * time.Minute

// sessionMeteringRequeueInterval is the M9 plan's "60s heartbeat": how often a live
// AgentSession's status.usage is re-rolled-up from Postgres. Matches this codebase's
// established self-polling pattern (see modelArtifactRequeueInterval/modelPoolRequeueInterval)
// rather than any push-based trigger — there is no watch on usage_events, since it isn't a
// Kubernetes object.
const sessionMeteringRequeueInterval = 60 * time.Second

// sessionClaimRequeueInterval is how often a session-scoped claim that is not Ready yet is
// re-read (M5b). This controller has no watch on SandboxClaims — the same no-Owns-on-third-
// party-CRDs posture as ManagedAgentReconciler — so a claim adopting a warm sandbox in
// seconds needs a faster poll than the metering heartbeat, and 3s is the cold-start floor
// anyway (a pod does not start faster).
const sessionClaimRequeueInterval = 3 * time.Second

// ttlRefreshSlack is how far a session claim's deadline must move forward before the TTL
// patch is re-issued: one metering heartbeat, so the deadline is refreshed about once per
// heartbeat while the session is active and never on a no-op pass.
const ttlRefreshSlack = 60 * time.Second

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

	// Applier issues the SSA patches for per-session SandboxClaims (M5b: the owning
	// ManagedAgent has sandbox.scope=session). Nil disables per-session sandboxes entirely —
	// the reconciler is then the metering heartbeat it always was.
	Applier *Applier

	// Instances brokers kagent 1.0 Sessions for sessions of agents rendered at
	// api.kagent.dev/v1alpha3: one kagent Session per AgentSession, created once the agent's
	// kagent Agent is Ready, deleted when the session ends or is deleted. Nil disables it.
	Instances instance.Broker
	// Kagent carries the API selection and kagent's namespace; only read when Instances is set.
	Kagent KagentOptions

	// LiteLLM, when set alongside Instances, mints one LiteLLM virtual key per session
	// (alias litellm.SessionKeyAlias) into an owned Secret named by
	// status.liteLLMKeySecretRef; the gateway's session router sends it as the A2A bearer and
	// kagent's ADK forwards it to the model, so LiteLLM attributes the call to the session
	// (Part 1 S4). Deleted with the instance when the session ends.
	LiteLLM *litellm.Client

	// Now is overridable for tests.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=agentsessions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=agentsessions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=agentsessions/finalizers,verbs=update

// Reconcile rolls metered usage onto status (the M9 heartbeat) and, for sessions of a
// sandbox.scope=session agent (M5b), owns the session's SandboxClaim: created against the
// agent's pool, its TTL anchored to the session's last metered activity, released when the
// session ends or its deadline passes.
func (r *AgentSessionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var session platformv1beta1.AgentSession
	if err := r.Get(ctx, req.NamespacedName, &session); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !session.DeletionTimestamp.IsZero() {
		// The session's SandboxClaim carries a controller ownerRef and is garbage-collected;
		// a kagent Session is not a Kubernetes object, so it is released here under
		// kagentInstanceFinalizer. The status rollup itself is derived from Postgres.
		return r.reconcileDelete(ctx, &session)
	}

	before := session.Status.DeepCopy()
	session.Status.ActiveTasks = int32(len(sessionActiveTasks(&session)))
	requeue, result, done, err := r.reconcileRuntime(ctx, &session)
	if err != nil || done {
		return result, err
	}

	finish := func(after time.Duration) (ctrl.Result, error) {
		if !equalSessionStatus(before, &session.Status) {
			if err := r.Status().Update(ctx, &session); err != nil {
				if apierrors.IsConflict(err) {
					return ctrl.Result{Requeue: true}, nil
				}
				return ctrl.Result{}, err
			}
		}
		if requeue > 0 && (after == 0 || requeue < after) {
			after = requeue
		}
		return ctrl.Result{RequeueAfter: after}, nil
	}

	if session.Status.EndedAt != nil {
		// Terminal: one last rollup already happened on the reconcile that observed
		// EndedAt being set; don't keep heartbeating a session that's already over. The
		// claim release above (if any) is written by finish.
		return finish(0)
	}

	if r.UsageStore == nil {
		return finish(sessionMeteringRequeueInterval)
	}

	usage, err := r.UsageStore.SumBySession(ctx, session.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	session.Status.Usage = agentSessionUsageFrom(usage)
	// The rollup is the heartbeat: write it even when the numbers did not move, exactly as
	// before M5b, so the status resourceVersion keeps proving the heartbeat runs.
	if err := r.Status().Update(ctx, &session); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	after := sessionMeteringRequeueInterval
	if requeue > 0 && requeue < after {
		after = requeue
	}
	return ctrl.Result{RequeueAfter: after}, nil
}

// reconcileRuntime dispatches the per-session runtime a session may own: a SandboxClaim
// (sandbox.scope=session, M5b) or a kagent 1.0 Session (item 3). done is true when the
// caller must return result immediately (a finalizer write happened).
func (r *AgentSessionReconciler) reconcileRuntime(
	ctx context.Context, session *platformv1beta1.AgentSession,
) (requeue time.Duration, result ctrl.Result, done bool, err error) {
	if r.Applier == nil && r.Instances == nil {
		return 0, ctrl.Result{}, false, nil
	}
	ma := &platformv1beta1.ManagedAgent{}
	err = r.Get(ctx, client.ObjectKey{Namespace: session.Namespace, Name: session.Spec.AgentRef}, ma)
	switch {
	case apierrors.IsNotFound(err):
		if session.Status.SandboxClaimRef != "" || session.Status.KagentInstanceID != "" {
			setCondition(&session.Status.Conditions, session.Generation, platformv1beta1.ConditionSandboxReady,
				metav1.ConditionFalse, "ManagedAgentNotFound", "owning ManagedAgent "+session.Spec.AgentRef+" is gone")
		}
		return 0, ctrl.Result{}, false, nil
	case err != nil:
		return 0, ctrl.Result{}, false, err
	case r.Applier != nil && ma.Spec.Sandbox.SessionScoped():
		requeue, err = r.reconcileSessionSandbox(ctx, session, ma)
		return requeue, ctrl.Result{}, false, err
	case r.Instances != nil && servedByKagentInstance(ma):
		if !controllerutil.ContainsFinalizer(session, kagentInstanceFinalizer) {
			controllerutil.AddFinalizer(session, kagentInstanceFinalizer)
			if err := r.Update(ctx, session); err != nil {
				if apierrors.IsConflict(err) {
					return 0, ctrl.Result{Requeue: true}, true, nil
				}
				return 0, ctrl.Result{}, true, err
			}
			return 0, ctrl.Result{Requeue: true}, true, nil
		}
		requeue, err = r.reconcileKagentInstance(ctx, session, ma)
		return requeue, ctrl.Result{}, false, err
	}
	return 0, ctrl.Result{}, false, nil
}

// reconcileDelete releases a session's kagent Session, if any, then clears the finalizer.
func (r *AgentSessionReconciler) reconcileDelete(ctx context.Context, s *platformv1beta1.AgentSession) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(s, kagentInstanceFinalizer) {
		return ctrl.Result{}, nil
	}
	if r.Instances != nil && s.Status.KagentInstanceID != "" {
		if err := r.Instances.Delete(ctx, s.Status.KagentInstanceID); err != nil {
			abandon, checkErr := r.abandonInstance(ctx, s, err)
			if checkErr != nil {
				return ctrl.Result{}, checkErr
			}
			if !abandon {
				return ctrl.Result{}, fmt.Errorf("deleting kagent Session %s: %w", s.Status.KagentInstanceID, err)
			}
			logf.FromContext(ctx).Info("Abandoned kagent Session: kagent refused to delete it and the namespace is being deleted",
				"instance", s.Status.KagentInstanceID, "reason", err.Error())
		}
	}
	if err := r.releaseSessionKey(ctx, s); err != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(s, kagentInstanceFinalizer)
	if err := r.Update(ctx, s); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// abandonInstance reports whether a session being deleted may let go of an instance kagent
// refused to delete (see kagentInstanceAbandonGrace): kagent answered, and refused, rather than
// being unreachable; the session's namespace is being deleted; and the grace has passed.
func (r *AgentSessionReconciler) abandonInstance(ctx context.Context, s *platformv1beta1.AgentSession, deleteErr error) (bool, error) {
	if code := grpcstatus.Code(deleteErr); code != codes.Aborted && code != codes.FailedPrecondition {
		return false, nil
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	if s.DeletionTimestamp == nil || now.Sub(s.DeletionTimestamp.Time) < kagentInstanceAbandonGrace {
		return false, nil
	}
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, client.ObjectKey{Name: s.Namespace}, ns); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return ns.DeletionTimestamp != nil, nil
}

// reconcileKagentInstance owns this session's kagent 1.0 Session (item 3, S6): created
// against the agent's Harness + AgentTemplate with the session's UID as the idempotent
// request id, polled to Ready, recorded on status (kagentInstanceID, endpoint = the kagent
// controller's gRPC address the session router bridges to), deleted when the session ends.
func (r *AgentSessionReconciler) reconcileKagentInstance(
	ctx context.Context, s *platformv1beta1.AgentSession, ma *platformv1beta1.ManagedAgent,
) (time.Duration, error) {
	if s.Status.EndedAt != nil {
		return 0, r.releaseKagentInstance(ctx, s, "session ended")
	}
	if s.Status.StartedAt == nil {
		t := s.CreationTimestamp
		s.Status.StartedAt = &t
	}
	set := func(status metav1.ConditionStatus, reason, msg string) {
		setCondition(&s.Status.Conditions, s.Generation, platformv1beta1.ConditionHarnessReady, status, reason, msg)
	}

	if r.LiteLLM != nil {
		// On this path the model call carries the session's own LiteLLM key, not the agent's, so
		// revoking only the agent's key after a provider-policy or residency denial would leave
		// every session reaching the withdrawn provider (found live, M23a). Release the key while
		// the agent is denied, and mint none; it is minted afresh once the agent is allowed.
		if c := meta.FindStatusCondition(ma.Status.Conditions, platformv1beta1.ConditionModelReady); c != nil && c.Reason == reasonProviderPolicyDenied {
			if err := r.releaseSessionKey(ctx, s); err != nil {
				return 0, err
			}
			// No endpoint, so the session router holds the session's calls and says why, instead
			// of bridging them to the instance with no key at all.
			s.Status.Endpoint = ""
			set(metav1.ConditionFalse, reasonProviderPolicyDenied, "the agent's model is denied by provider policy or data residency; the session's model key is revoked until it is allowed again")
			return 0, nil
		}
		if err := r.ensureSessionKey(ctx, s, ma); err != nil {
			set(metav1.ConditionFalse, "SessionKeyFailed", err.Error())
			return sessionClaimRequeueInterval, nil
		}
	}

	var inst instance.Instance
	var err error
	if s.Status.KagentInstanceID == "" {
		// kagent pins a session to the agent's revision at creation, and the pool the session is
		// recorded against must be that revision's. Right after a class change the Harness names
		// the new pool before kagent serves the new revision, so wait until the agent is Ready for
		// its current spec.
		if c := meta.FindStatusCondition(ma.Status.Conditions, platformv1beta1.ConditionHarnessReady); c == nil ||
			c.Status != metav1.ConditionTrue || c.ObservedGeneration != ma.Generation {
			set(metav1.ConditionFalse, "KagentAgentNotReady", "the agent is not Ready for its current spec yet")
			return sessionClaimRequeueInterval, nil
		}
		class, problem, err := sandboxclass.Get(ctx, r.Client, ma)
		if err != nil {
			return 0, err
		}
		if problem != nil {
			set(metav1.ConditionFalse, problem.Reason, problem.Message)
			return sessionClaimRequeueInterval, nil
		}
		pool := r.Kagent.workerPoolFor(class)
		inst, err = r.Instances.Create(ctx, s.Namespace, kagent.AgentName(ma), string(s.UID))
		if errors.Is(err, instance.ErrNotReady) {
			set(metav1.ConditionFalse, "KagentAgentNotReady", err.Error())
			return sessionClaimRequeueInterval, nil
		}
		if err != nil {
			set(metav1.ConditionFalse, "KagentInstanceCreateFailed", err.Error())
			return sessionClaimRequeueInterval, nil
		}
		s.Status.KagentInstanceID = inst.ID
		s.Status.WorkerPool = pool
	} else {
		inst, err = r.Instances.Get(ctx, s.Status.KagentInstanceID)
		if err != nil {
			set(metav1.ConditionFalse, "KagentInstanceUnreachable", err.Error())
			return sessionClaimRequeueInterval, nil
		}
	}
	switch inst.State {
	case instance.StateReady:
		s.Status.Endpoint = r.Kagent.GRPCTarget()
		set(metav1.ConditionTrue, "KagentInstanceReady", "instance "+inst.ID)
		return 0, nil
	case instance.StateFailed:
		set(metav1.ConditionFalse, "KagentInstanceFailed", inst.Failure)
		return 0, nil
	case instance.StateGone:
		return 0, r.endSessionKagent(ctx, s, sessionEndReasonInstanceGone, "kagent instance "+inst.ID+" is gone")
	default:
		set(metav1.ConditionFalse, "KagentInstanceNotReady", "instance "+inst.ID+" is "+string(inst.State))
		return sessionClaimRequeueInterval, nil
	}
}

func (r *AgentSessionReconciler) endSessionKagent(ctx context.Context, s *platformv1beta1.AgentSession, reason, why string) error {
	now := metav1.Now()
	s.Status.EndedAt = &now
	metricSessionsEnded.WithLabelValues(reason).Inc()
	return r.releaseKagentInstance(ctx, s, why)
}

// sessionKeySecretName names the Secret holding a session's LiteLLM virtual key.
func sessionKeySecretName(s *platformv1beta1.AgentSession) string { return s.Name + "-litellm-key" }

// ensureSessionKey mints the session's LiteLLM virtual key (once) into an owned Secret and
// records it in status.liteLLMKeySecretRef. LiteLLM only ever returns a key's plaintext on
// creation, so a Secret that went missing means the alias is deleted and minted again.
func (r *AgentSessionReconciler) ensureSessionKey(ctx context.Context, s *platformv1beta1.AgentSession, ma *platformv1beta1.ManagedAgent) error {
	name := sessionKeySecretName(s)
	if s.Status.LiteLLMKeySecretRef == name {
		if err := r.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: name}, &corev1.Secret{}); err == nil {
			return nil
		} else if !apierrors.IsNotFound(err) {
			return err
		}
	}
	alias := litellm.SessionKeyAlias(s.Namespace, ma.Name, s.Name)
	var teamID string
	if ma.Spec.TenantRef != "" {
		teamID = litellm.TeamID(ma.Spec.TenantRef)
	}
	target, err := resolveModelTarget(ctx, r.Client, true, ma, "")
	if err != nil {
		return fmt.Errorf("resolving the agent's model: %w", err)
	}
	opts := litellm.KeyOptions{
		Models:   []string{target.RouterModelName},
		TeamID:   teamID,
		Metadata: map[string]string{"tenant": ma.Spec.TenantRef, "agent": ma.Name, "session": s.Name},
	}
	result, err := r.LiteLLM.EnsureKey(ctx, alias, opts)
	if err != nil {
		return fmt.Errorf("minting session key: %w", err)
	}
	if !result.Created {
		// The key exists but its Secret does not (or was never recorded): the plaintext is
		// gone with it, so start over under the same alias.
		if err := r.LiteLLM.DeleteKey(ctx, alias); err != nil {
			return fmt.Errorf("re-minting session key: %w", err)
		}
		if result, err = r.LiteLLM.EnsureKey(ctx, alias, opts); err != nil {
			return fmt.Errorf("re-minting session key: %w", err)
		}
	}
	secret := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{Kind: "Secret", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace, Labels: map[string]string{platformv1beta1.LabelSession: s.Name, platformv1beta1.LabelAgent: ma.Name}},
		StringData: map[string]string{kagent.APIKeySecretKey: result.Key},
	}
	if err := controllerutil.SetControllerReference(s, secret, r.Scheme); err != nil {
		return fmt.Errorf("owning session key Secret: %w", err)
	}
	if err := r.Create(ctx, secret); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating session key Secret: %w", err)
		}
		if err := r.Update(ctx, secret); err != nil {
			return fmt.Errorf("updating session key Secret: %w", err)
		}
	}
	s.Status.LiteLLMKeySecretRef = name
	return nil
}

// releaseSessionKey deletes the session's LiteLLM key and its Secret (the session object
// itself stays as history, so the owner reference alone would keep the Secret around).
func (r *AgentSessionReconciler) releaseSessionKey(ctx context.Context, s *platformv1beta1.AgentSession) error {
	if r.LiteLLM == nil || s.Status.LiteLLMKeySecretRef == "" {
		return nil
	}
	ma := &platformv1beta1.ManagedAgent{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: s.Spec.AgentRef}, ma); err == nil {
		if err := r.LiteLLM.DeleteKey(ctx, litellm.SessionKeyAlias(s.Namespace, ma.Name, s.Name)); err != nil {
			return fmt.Errorf("deleting session key: %w", err)
		}
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: s.Status.LiteLLMKeySecretRef, Namespace: s.Namespace}}
	if err := r.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting session key Secret: %w", err)
	}
	s.Status.LiteLLMKeySecretRef = ""
	return nil
}

// releaseKagentInstance deletes the session's instance and its key, and clears the endpoint
// so the router answers 410; kagentInstanceID stays as history.
func (r *AgentSessionReconciler) releaseKagentInstance(ctx context.Context, s *platformv1beta1.AgentSession, why string) error {
	if s.Status.KagentInstanceID != "" && s.Status.Endpoint != "" {
		if err := r.Instances.Delete(ctx, s.Status.KagentInstanceID); err != nil {
			return fmt.Errorf("releasing kagent Session: %w", err)
		}
	}
	if err := r.releaseSessionKey(ctx, s); err != nil {
		return err
	}
	s.Status.Endpoint = ""
	setCondition(&s.Status.Conditions, s.Generation, platformv1beta1.ConditionHarnessReady, metav1.ConditionFalse, "KagentInstanceReleased", why)
	return nil
}

// equalSessionStatus is the "did the sandbox path change anything" check finish uses to avoid
// an empty status write on the terminal path.
func equalSessionStatus(a, b *platformv1beta1.AgentSessionStatus) bool {
	if a.SandboxClaimRef != b.SandboxClaimRef || a.SandboxID != b.SandboxID || a.Endpoint != b.Endpoint || a.KagentInstanceID != b.KagentInstanceID ||
		a.LiteLLMKeySecretRef != b.LiteLLMKeySecretRef || a.ActiveTasks != b.ActiveTasks ||
		(a.EndedAt == nil) != (b.EndedAt == nil) || (a.StartedAt == nil) != (b.StartedAt == nil) ||
		len(a.Conditions) != len(b.Conditions) {
		return false
	}
	for i := range a.Conditions {
		if a.Conditions[i].Type != b.Conditions[i].Type || a.Conditions[i].Status != b.Conditions[i].Status ||
			a.Conditions[i].Reason != b.Conditions[i].Reason || a.Conditions[i].Message != b.Conditions[i].Message {
			return false
		}
	}
	return true
}

// reconcileSessionSandbox owns this session's SandboxClaim (M5b). It returns how soon to look
// again: sessionClaimRequeueInterval while the claim is not Ready, 0 (heartbeat cadence) once
// it is or once the session is over.
func (r *AgentSessionReconciler) reconcileSessionSandbox(
	ctx context.Context, s *platformv1beta1.AgentSession, ma *platformv1beta1.ManagedAgent,
) (time.Duration, error) {
	if s.Status.EndedAt != nil {
		return 0, r.releaseSessionClaim(ctx, s, "session ended")
	}
	if s.Status.StartedAt == nil {
		t := s.CreationTimestamp
		s.Status.StartedAt = &t
	}

	warmPoolName := ma.Spec.Sandbox.WarmPool
	if warmPoolName == "" {
		// The agent-level SandboxReconciler owns the per-agent pool (template, guardian,
		// tools env) and keeps it alive for exactly this: every session claims from it.
		warmPoolName = sandbox.WarmPoolName(ma)
	}
	desired, err := sandbox.BuildSessionClaim(s, ma, warmPoolName)
	if err != nil {
		return 0, fmt.Errorf("building session SandboxClaim: %w", err)
	}
	// Like an agent's own claim, a session's follows its pool's template: agent-sandbox makes
	// the Sandbox once and never rolls it, so a claim from an older template is recreated.
	hash, err := poolTemplateHash(ctx, r.Client, ma.Namespace, warmPoolName)
	if err != nil {
		return 0, err
	}
	var current *unstructured.Unstructured
	stale := false
	if hash != "" {
		desired.SetAnnotations(map[string]string{platformv1beta1.AnnotationSandboxTemplateHash: hash})
		if current, stale, err = staleClaim(ctx, r.Client, desired, hash); err != nil {
			return 0, err
		}
	}
	if stale {
		if err := r.Delete(ctx, current); err != nil && !apierrors.IsNotFound(err) {
			return 0, fmt.Errorf("recreating session SandboxClaim for the changed template: %w", err)
		}
		setCondition(&s.Status.Conditions, s.Generation, platformv1beta1.ConditionSandboxReady,
			metav1.ConditionFalse, reasonSandboxRecreating, sandboxRecreatingMessage)
		return sessionClaimRequeueInterval, nil
	}
	if err := r.Applier.Apply(ctx, desired, s); err != nil {
		return 0, fmt.Errorf("applying session SandboxClaim: %w", err)
	}
	s.Status.SandboxClaimRef = desired.GetName()

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(sandbox.SandboxClaimGVK)
	if err := r.Get(ctx, client.ObjectKeyFromObject(desired), live); err != nil {
		return 0, fmt.Errorf("reading back session SandboxClaim: %w", err)
	}

	expired, err := r.reconcileSessionTTL(ctx, s, ma, live)
	if err != nil {
		return 0, fmt.Errorf("reconciling session SandboxClaim TTL: %w", err)
	}
	if expired {
		return 0, r.endSession(ctx, s, sessionEndReasonTTLExpired, "claim TTL expired after "+sessionTTL(ma).String()+" without activity")
	}

	ready, msg := sandbox.ClaimReady(live)
	if !ready {
		setCondition(&s.Status.Conditions, s.Generation, platformv1beta1.ConditionSandboxReady,
			metav1.ConditionFalse, "SandboxClaimNotReady", msg)
		return sessionClaimRequeueInterval, nil
	}

	resolved, err := r.resolveSessionEndpoint(ctx, s, ma, live)
	if err != nil {
		return 0, err
	}
	if !resolved {
		// Ready claim, no Sandbox behind it: agent-sandbox shut it down (TTL) and the claim
		// has not caught up. The session is over either way.
		return 0, r.endSession(ctx, s, sessionEndReasonSandboxGone, "sandbox is gone")
	}
	setCondition(&s.Status.Conditions, s.Generation, platformv1beta1.ConditionSandboxReady,
		metav1.ConditionTrue, "SandboxClaimReady", "")
	return 0, nil
}

// sessionTTL is the agent's configured idle window, defaulted like the agent-level claim's.
func sessionTTL(ma *platformv1beta1.ManagedAgent) time.Duration {
	ttl := time.Duration(ma.Spec.Sandbox.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = defaultSandboxTTL
	}
	return ttl
}

// sessionLastActivity is the session's most recent activity signal, or nil when nothing has
// happened since creation: the later of its last metered model call
// (status.usage.lastEventTime, the M9 heartbeat's rollup) and the last turn the session router
// routed to it (the platform.agentidp.io/last-activity annotation, stamped by the ext-proc pod
// — see GatewayExtProcSessionActivityRecorder). The annotation is what keeps a session alive
// whose model calls are not attributed to it (no guardian in the path, or a turn that never
// reached the model).
func sessionLastActivity(s *platformv1beta1.AgentSession) *time.Time {
	var latest *time.Time
	if t := s.Status.Usage.LastEventTime; t != nil {
		latest = &t.Time
	}
	if raw := s.Annotations[platformv1beta1.AnnotationLastActivity]; raw != "" {
		if t, err := time.Parse(time.RFC3339, raw); err == nil && (latest == nil || t.After(*latest)) {
			latest = &t
		}
	}
	return latest
}

// sessionTTLAnchor is the moment the idle window counts from: now while the session has a task
// running (sessionActiveTasks: a turn sent without waiting runs on with no one watching), else
// its last activity (sessionLastActivity) when there is any, else its creation.
func sessionTTLAnchor(s *platformv1beta1.AgentSession) time.Time {
	if len(sessionActiveTasks(s)) > 0 {
		return time.Now()
	}
	anchor := s.CreationTimestamp.Time
	if t := sessionLastActivity(s); t != nil && t.After(anchor) {
		anchor = *t
	}
	return anchor
}

// reconcileSessionTTL bootstraps or refreshes the claim's shutdownTime under ttlFieldManager
// (never through the main Apply — see SandboxReconciler.reconcileTTL) and reports whether
// the existing deadline has already passed.
func (r *AgentSessionReconciler) reconcileSessionTTL(
	ctx context.Context, s *platformv1beta1.AgentSession, ma *platformv1beta1.ManagedAgent, live *unstructured.Unstructured,
) (expired bool, err error) {
	existing, found, err := sandbox.ClaimShutdownTime(live)
	if err != nil {
		return false, err
	}
	now := time.Now()
	if found && existing.Before(now) {
		return true, nil
	}
	desired := sessionTTLAnchor(s).Add(sessionTTL(ma))
	if found && !desired.After(existing.Add(ttlRefreshSlack)) {
		return false, nil
	}
	patch, err := sandbox.BuildNamedTTLPatch(s.Namespace, sandbox.SessionClaimName(s), desired)
	if err != nil {
		return false, err
	}
	return false, r.Patch(ctx, patch, client.Apply, //nolint:staticcheck // see Applier.Apply's identical rationale
		client.FieldOwner(ttlFieldManager), client.ForceOwnership)
}

// resolveSessionEndpoint records the adopted Sandbox and its per-session address on the
// session. false (and no error) when the claim names a Sandbox that no longer exists.
func (r *AgentSessionReconciler) resolveSessionEndpoint(
	ctx context.Context, s *platformv1beta1.AgentSession, ma *platformv1beta1.ManagedAgent, claim *unstructured.Unstructured,
) (bool, error) {
	sandboxName, ok := sandbox.ClaimSandboxName(claim)
	if !ok {
		return true, nil // Ready without a name yet: keep the previous endpoint, if any
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(sandbox.SandboxGVK)
	if err := r.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: sandboxName}, live); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	fqdn, ok := sandbox.SandboxServiceFQDN(live)
	if !ok {
		return true, nil
	}
	s.Status.SandboxID = sandboxName
	s.Status.Endpoint = fmt.Sprintf("http://%s:%d", fqdn, harnessA2APort(ctx, r.Client, ma))
	return true, nil
}

// endSession marks the session terminal, counts why (metricSessionsEnded) and releases its claim.
func (r *AgentSessionReconciler) endSession(ctx context.Context, s *platformv1beta1.AgentSession, reason, why string) error {
	now := metav1.Now()
	s.Status.EndedAt = &now
	metricSessionsEnded.WithLabelValues(reason).Inc()
	return r.releaseSessionClaim(ctx, s, why)
}

// releaseSessionClaim deletes the session's claim (agent-sandbox removes the Sandbox with
// it), clears the endpoint so the router answers 410 instead of proxying into nothing, and
// says why. sandboxClaimRef and sandboxID stay, as history.
func (r *AgentSessionReconciler) releaseSessionClaim(ctx context.Context, s *platformv1beta1.AgentSession, why string) error {
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(sandbox.SandboxClaimGVK)
	claim.SetName(sandbox.SessionClaimName(s))
	claim.SetNamespace(s.Namespace)
	if err := r.Delete(ctx, claim); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return fmt.Errorf("releasing session SandboxClaim: %w", err)
	}
	s.Status.Endpoint = ""
	setCondition(&s.Status.Conditions, s.Generation, platformv1beta1.ConditionSandboxReady,
		metav1.ConditionFalse, "SandboxReleased", why)
	return nil
}

func agentSessionUsageFrom(u metering.AgentUsage) platformv1beta1.AgentSessionUsage {
	out := platformv1beta1.AgentSessionUsage{
		TokensIn:       u.TokensIn,
		TokensOut:      u.TokensOut,
		SandboxSeconds: u.SandboxSeconds,
		A2ACalls:       u.A2ACalls,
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
		For(&platformv1beta1.AgentSession{}).
		// An agent's ModelReady turning to (or from) ProviderPolicyDenied is what revokes (or
		// re-mints) its sessions' model keys; the sessions name their agent.
		Watches(&platformv1beta1.ManagedAgent{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			var sessions platformv1beta1.AgentSessionList
			if err := mgr.GetClient().List(ctx, &sessions, client.InNamespace(obj.GetNamespace()),
				client.MatchingFields{IndexAgentSessionByAgentRef: obj.GetName()}); err != nil {
				return nil
			}
			out := make([]reconcile.Request, 0, len(sessions.Items))
			for i := range sessions.Items {
				if sessions.Items[i].Status.EndedAt == nil {
					out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&sessions.Items[i])})
				}
			}
			return out
		})).
		Named("agentsession").
		Complete(r)
}
