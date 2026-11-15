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
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/netpolicy"
	"github.com/intutic/agent-idp/pkg/sandboxclass"
	"github.com/intutic/agent-idp/pkg/substrate"
)

// Workspace conditions.
const (
	conditionWorkspaceTenantResolved   = "TenantResolved"
	conditionWorkspaceQuotaReady       = "QuotaReady"
	conditionWorkspaceWorkerPoolReady  = "WorkerPoolReady"
	conditionWorkspaceCredentialPolicy = "CredentialPolicyReady"
	// conditionWorkspaceClassPools covers the pools of the Substrate SandboxClasses this namespace's
	// agents name. It never decides Ready: a class pool that cannot start (a microvm class on a
	// node without KVM) must not take the namespace's default pool down with it.
	conditionWorkspaceClassPools = "SandboxClassPoolsReady"
	conditionWorkspaceReady      = "Ready"
)

const (
	// workspaceFinalizer guards the two things ownerRefs cannot: the namespace label and the
	// namespace's entry in Substrate's credential policy, both on objects the Workspace does not own.
	workspaceFinalizer = "platform.agentidp.io/workspace"
	// workspaceFieldManager owns exactly the fields this reconciler writes on objects it does not
	// own (the Namespace's tenant label, the credential-policy ConfigMap key, the provider
	// Deployment's hash annotation) — its own manager, so a partial apply never claims the rest
	// (see ssa.go's doc and the ToolBinding precedent).
	workspaceFieldManager = "agent-idp-operator-workspace"
	// workspaceResyncInterval re-checks the pool and the policy: the ConfigMap has no owner and
	// `helm upgrade substrate` rewrites it from chart values, dropping the operator's entries until
	// the next pass merges them back.
	workspaceResyncInterval = 5 * time.Minute
	// workspaceQuotaName is the per-namespace ResourceQuota rendered from the Tenant's quotas.
	workspaceQuotaName = "agentidp-tenant"
	// credentialPolicyHashAnnotation on the provider's pod template restarts it when the policy
	// changes (the chart does the same with checksum/namespace-policy on helm upgrade).
	credentialPolicyHashAnnotation = "agentidp.io/namespace-policy-hash"
)

// SubstrateOptions locates the Substrate installation the Workspace reconciler onboards
// namespaces into. Zero values mean the defaults hack/kind/install-kagent-v1.sh installs.
type SubstrateOptions struct {
	// Namespace is where Substrate runs (ate-system).
	Namespace string
	// WorkerReplicas is the per-namespace pool size (chart kagent.workerReplicas, default 1).
	WorkerReplicas int64
	// RestartCredentialProvider re-pins the provider Deployment's pod template on policy changes.
	// Off when the provider hot-reloads its policy file (checked on the lane; see the docs).
	RestartCredentialProvider bool
	// WorkerSCCRole is the ClusterRole that may use the SecurityContextConstraints Substrate's
	// workers need on OpenShift (SUBSTRATE_WORKER_SCC_ROLE); each namespace's worker ServiceAccount
	// is bound to it. Empty binds nothing (every other cluster).
	WorkerSCCRole string
}

// substrateWorkerSCCBinding is the RoleBinding that grants a namespace's workers WorkerSCCRole.
const substrateWorkerSCCBinding = "agentidp-substrate-worker-scc"

func (o SubstrateOptions) namespace() string {
	if o.Namespace != "" {
		return o.Namespace
	}
	return "ate-system"
}

// WorkspaceReconciler makes a Workspace (a namespace bound to a Tenant) an onboarded namespace:
//
//  1. the Namespace carries LabelTenant, so per-tenant selectors (NetworkPolicies, quotas,
//     dashboards) have something to match;
//  2. a ResourceQuota renders the Tenant's quotas as hard per-namespace limits — GPU requests
//     from maxGPUs and an object-count cap on ManagedAgents from maxAgents (the webhook's
//     tenant-wide count is advisory and cache-lagged; this is the hard stop);
//  3. on the kagent 1.0 path, an Agent Substrate WorkerPool in the namespace (kagent resolves a
//     Harness's workerPoolRef there, found live 2026-09-23) copying kagent's own pool shape, and
//     the namespace's entry in Substrate's credential-provider policy — the two hand-made steps
//     the M4b gate used to do.
//
// Everything the Workspace can own it owns (ResourceQuota, WorkerPool). The label and the policy
// entry live on objects it cannot own, so a finalizer removes them.
type WorkspaceReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	Applier   *Applier
	Kagent    KagentOptions
	Substrate SubstrateOptions
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=workspaces,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=workspaces/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=workspaces/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups="",resources=resourcequotas,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=ate.dev,resources=workerpools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=bind,resourceNames=agentidp-substrate-worker-scc

// Reconcile implements the flow above.
func (r *WorkspaceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ws := &platformv1beta1.Workspace{}
	if err := r.Get(ctx, req.NamespacedName, ws); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !ws.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, ws)
	}
	if !controllerutil.ContainsFinalizer(ws, workspaceFinalizer) {
		controllerutil.AddFinalizer(ws, workspaceFinalizer)
		if err := r.Update(ctx, ws); err != nil {
			return ctrl.Result{}, err
		}
	}

	tenant := &platformv1beta1.Tenant{}
	if err := r.Get(ctx, types.NamespacedName{Name: ws.Spec.TenantRef}, tenant); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		setCondition(&ws.Status.Conditions, ws.Generation, conditionWorkspaceTenantResolved, metav1.ConditionFalse,
			"TenantNotFound", "Tenant "+ws.Spec.TenantRef+" does not exist")
		setCondition(&ws.Status.Conditions, ws.Generation, conditionWorkspaceReady, metav1.ConditionFalse, "TenantNotFound", "")
		// The Tenant watch re-enqueues on creation; the short requeue covers a Tenant created
		// under a name this cache had not indexed yet.
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.Status().Update(ctx, ws)
	}
	setCondition(&ws.Status.Conditions, ws.Generation, conditionWorkspaceTenantResolved, metav1.ConditionTrue, "TenantResolved", "")

	if err := r.labelNamespace(ctx, ws.Namespace, tenant.Name); err != nil {
		return ctrl.Result{}, fmt.Errorf("labelling namespace %s: %w", ws.Namespace, err)
	}
	if err := r.applyQuota(ctx, ws, tenant); err != nil {
		setCondition(&ws.Status.Conditions, ws.Generation, conditionWorkspaceQuotaReady, metav1.ConditionFalse, "QuotaApplyFailed", err.Error())
		return ctrl.Result{}, r.Status().Update(ctx, ws)
	}
	setCondition(&ws.Status.Conditions, ws.Generation, conditionWorkspaceQuotaReady, metav1.ConditionTrue, "QuotaApplied", "")

	ready := true
	poolReady, msg, err := r.applyWorkerPool(ctx, ws)
	if err != nil {
		setCondition(&ws.Status.Conditions, ws.Generation, conditionWorkspaceWorkerPoolReady, metav1.ConditionFalse, "WorkerPoolApplyFailed", err.Error())
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.Status().Update(ctx, ws)
	}
	if poolReady {
		setCondition(&ws.Status.Conditions, ws.Generation, conditionWorkspaceWorkerPoolReady, metav1.ConditionTrue, "WorkerPoolReady", msg)
	} else {
		ready = false
		setCondition(&ws.Status.Conditions, ws.Generation, conditionWorkspaceWorkerPoolReady, metav1.ConditionFalse, "WorkerPoolNotReady", msg)
	}
	if err := r.ensureCredentialPolicy(ctx, ws.Namespace, true); err != nil {
		setCondition(&ws.Status.Conditions, ws.Generation, conditionWorkspaceCredentialPolicy, metav1.ConditionFalse, "CredentialPolicyFailed", err.Error())
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.Status().Update(ctx, ws)
	}
	setCondition(&ws.Status.Conditions, ws.Generation, conditionWorkspaceCredentialPolicy, metav1.ConditionTrue, "CredentialPolicyMerged", "")

	classPoolsReady, reason, msg := r.applyClassPools(ctx, ws)
	classStatus := metav1.ConditionTrue
	if !classPoolsReady {
		classStatus = metav1.ConditionFalse
	}
	setCondition(&ws.Status.Conditions, ws.Generation, conditionWorkspaceClassPools, classStatus, reason, msg)

	if ready {
		setCondition(&ws.Status.Conditions, ws.Generation, conditionWorkspaceReady, metav1.ConditionTrue, "Onboarded", "")
	} else {
		setCondition(&ws.Status.Conditions, ws.Generation, conditionWorkspaceReady, metav1.ConditionFalse, "WorkerPoolNotReady", "")
	}
	if err := r.Status().Update(ctx, ws); err != nil {
		return ctrl.Result{}, err
	}
	if !ready {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	if !classPoolsReady {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	return ctrl.Result{RequeueAfter: workspaceResyncInterval}, nil
}

// labelNamespace stamps LabelTenant on the namespace under this reconciler's own field manager —
// a partial apply of one label on an object nobody here owns.
func (r *WorkspaceReconciler) labelNamespace(ctx context.Context, namespace, tenant string) error {
	patch := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": namespace, "labels": map[string]any{platformv1beta1.LabelTenant: tenant}},
	}}
	return r.Patch(ctx, patch, client.Apply, //nolint:staticcheck // unstructured has no ApplyConfiguration; see Applier.Apply
		client.FieldOwner(workspaceFieldManager), client.ForceOwnership)
}

// applyQuota renders the Tenant's quotas as a ResourceQuota owned by the Workspace. No quota
// configured → no object (and any earlier one is deleted), so a tenant without limits is not
// silently capped at zero.
func (r *WorkspaceReconciler) applyQuota(ctx context.Context, ws *platformv1beta1.Workspace, tenant *platformv1beta1.Tenant) error {
	hard := corev1.ResourceList{}
	if tenant.Spec.Quotas.MaxGPUs > 0 {
		hard["requests.nvidia.com/gpu"] = *resource.NewQuantity(int64(tenant.Spec.Quotas.MaxGPUs), resource.DecimalSI)
	}
	if tenant.Spec.Quotas.MaxAgents > 0 {
		hard["count/managedagents.platform.agentidp.io"] = *resource.NewQuantity(int64(tenant.Spec.Quotas.MaxAgents), resource.DecimalSI)
	}
	quota := &corev1.ResourceQuota{
		TypeMeta:   metav1.TypeMeta{Kind: "ResourceQuota", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: workspaceQuotaName, Namespace: ws.Namespace},
	}
	if len(hard) == 0 {
		err := r.Delete(ctx, quota)
		return client.IgnoreNotFound(err)
	}
	quota.Spec.Hard = hard
	return r.Applier.Apply(ctx, quota, ws)
}

// applyWorkerPool creates the namespace's Substrate WorkerPool from kagent's own pool and reports
// its readiness.
func (r *WorkspaceReconciler) applyWorkerPool(ctx context.Context, ws *platformv1beta1.Workspace) (bool, string, error) {
	poolName := r.Kagent.workerPool()
	source := &unstructured.Unstructured{}
	source.SetGroupVersionKind(substrate.WorkerPoolGVK)
	if err := r.Get(ctx, types.NamespacedName{Namespace: r.Kagent.namespace(), Name: poolName}, source); err != nil {
		if apierrors.IsNotFound(err) {
			return false, "", fmt.Errorf("kagent's WorkerPool %s/%s not found; is kagent 1.0 installed with substrateWorkerPool.create=true?", r.Kagent.namespace(), poolName)
		}
		return false, "", err
	}
	pool, err := substrate.BuildWorkerPool(ws.Namespace, poolName, source, r.Substrate.WorkerReplicas)
	if err != nil {
		return false, "", err
	}
	if role := r.Substrate.WorkerSCCRole; role != "" {
		// OpenShift: the namespace's pools (this one and every class pool) share one worker
		// ServiceAccount, which the restricted SCCs refuse.
		binding := &rbacv1.RoleBinding{
			TypeMeta:   metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "RoleBinding"},
			ObjectMeta: metav1.ObjectMeta{Name: substrateWorkerSCCBinding, Namespace: ws.Namespace},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: substrate.WorkerServiceAccount, Namespace: ws.Namespace}},
		}
		if err := r.Applier.Apply(ctx, binding, ws); err != nil {
			return false, "", fmt.Errorf("applying RoleBinding %s: %w", substrateWorkerSCCBinding, err)
		}
	}
	if err := r.Applier.Apply(ctx, pool, ws); err != nil {
		return false, "", err
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(substrate.WorkerPoolGVK)
	if err := r.Get(ctx, client.ObjectKeyFromObject(pool), live); err != nil {
		return false, "", err
	}
	// The pool's workers get their NetworkPolicy here too (pkg/netpolicy): isolation on Substrate
	// is per pool and namespace, and the pool is the Workspace's — so the policy is as well.
	policy := netpolicy.BuildWorkerPoolNetworkPolicy(ws.Namespace, poolName, substrate.WorkerPoolSelector(live), r.Kagent.namespace(), r.Substrate.namespace())
	if err := r.Applier.Apply(ctx, policy, ws); err != nil {
		return false, "", fmt.Errorf("applying %s: %w", policy.Name, err)
	}
	ready, msg := substrate.WorkerPoolReady(live)
	return ready, msg, nil
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=managedagents,verbs=get;list;watch

// applyClassPools gives every Substrate SandboxClass an agent in the namespace names its own
// WorkerPool (substrate.ClassPoolName) and NetworkPolicy, and deletes the class pools no agent
// names any more. Agents with a placement are hub templates and run elsewhere; agents being
// deleted still count, so kagent can tear their actors down first. A class that is missing,
// not Ready, or not a Substrate class gets no new pool (the agent's own conditions say why), but
// a pool it already has stays while an agent names the class: a class being edited, briefly
// unreadable or not Ready must not take running actors down. Errors are reported per class,
// sorted, never returned: a class pool must not stop the rest of onboarding.
func (r *WorkspaceReconciler) applyClassPools(ctx context.Context, ws *platformv1beta1.Workspace) (bool, string, string) {
	agents := &platformv1beta1.ManagedAgentList{}
	if err := r.List(ctx, agents, client.InNamespace(ws.Namespace)); err != nil {
		return false, "ClassPoolsFailed", "listing ManagedAgents: " + err.Error()
	}
	services := &platformv1beta1.SandboxServiceList{}
	if err := r.List(ctx, services, client.InNamespace(ws.Namespace)); err != nil {
		return false, "ClassPoolsFailed", "listing SandboxServices: " + err.Error()
	}
	// The classes named here: by agents that run here (a placed one is a hub template) and by
	// sandbox services, whose sandboxes are actors in the class's pool.
	type user struct {
		class string
		agent *platformv1beta1.ManagedAgent
	}
	var users []user
	for i := range agents.Items {
		if ma := &agents.Items[i]; ma.Spec.Sandbox.ClassName != "" && ma.Spec.Placement == nil {
			users = append(users, user{ma.Spec.Sandbox.ClassName, ma})
		}
	}
	for i := range services.Items {
		if c := services.Items[i].Spec.ClassName; c != "" {
			users = append(users, user{class: c})
		}
	}
	named := map[string]bool{}
	desired := map[string]*platformv1beta1.SandboxClass{}
	var problems []string
	for _, u := range users {
		name := u.class
		named[name] = true
		if desired[name] != nil {
			continue
		}
		class := &platformv1beta1.SandboxClass{}
		if err := r.Get(ctx, client.ObjectKey{Name: name}, class); err != nil {
			if !apierrors.IsNotFound(err) {
				problems = append(problems, fmt.Sprintf("SandboxClass %s: %v", name, err))
			}
			continue
		}
		if class.Spec.Provider != platformv1beta1.SandboxProviderSubstrate || (u.agent != nil && sandboxclass.Fits(class, u.agent) != nil) {
			continue
		}
		if p := sandboxclass.Ready(class); p != nil {
			problems = append(problems, p.Message)
			continue
		}
		desired[name] = class
	}

	base := r.Kagent.workerPool()
	if len(desired) > 0 {
		source := &unstructured.Unstructured{}
		source.SetGroupVersionKind(substrate.WorkerPoolGVK)
		if err := r.Get(ctx, types.NamespacedName{Namespace: r.Kagent.namespace(), Name: base}, source); err != nil {
			return false, "ClassPoolsFailed", fmt.Sprintf("reading kagent's WorkerPool %s/%s: %v", r.Kagent.namespace(), base, err)
		}
		for _, name := range slices.Sorted(maps.Keys(desired)) {
			if msg := r.applyClassPool(ctx, ws, base, desired[name], source); msg != "" {
				problems = append(problems, msg)
			}
		}
	}
	draining, err := r.drainingPools(ctx, ws.Namespace, base, named)
	if err != nil {
		return false, "ClassPoolsFailed", err.Error()
	}
	if msg := r.pruneClassPools(ctx, ws, base, named, draining); msg != "" {
		problems = append(problems, msg)
	}
	slices.Sort(problems)
	problems = slices.Compact(problems)
	drainNote := drainingNote(draining)
	switch {
	case len(problems) > 0 && drainNote != "":
		return false, "ClassPoolsNotReady", strings.Join(problems, "; ") + "; " + drainNote
	case len(problems) > 0:
		return false, "ClassPoolsNotReady", strings.Join(problems, "; ")
	case drainNote != "":
		return true, "ClassPoolsDraining", drainNote
	case len(desired) == 0:
		return true, "NoClassPools", "no agent here names a Substrate SandboxClass"
	}
	return true, "ClassPoolsReady", fmt.Sprintf("pools ready for %s", strings.Join(slices.Sorted(maps.Keys(desired)), ", "))
}

// drainingPools are the class pools no agent here names any more that a live session was created
// against, with how many: kagent keeps such a session on that pool's template (found live
// 2026-11-14, provider-hub part 2 slice 12), so the pool stays until the session ends.
func (r *WorkspaceReconciler) drainingPools(ctx context.Context, namespace, base string, named map[string]bool) (map[string]int, error) {
	sessions := &platformv1beta1.AgentSessionList{}
	if err := r.List(ctx, sessions, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("listing AgentSessions: %w", err)
	}
	draining := map[string]int{}
	for i := range sessions.Items {
		if s := &sessions.Items[i]; s.Status.EndedAt == nil && s.Status.WorkerPool != "" && s.DeletionTimestamp.IsZero() {
			draining[s.Status.WorkerPool]++
		}
	}
	for name := range named {
		delete(draining, substrate.ClassPoolName(base, name))
	}
	return draining, nil
}

// drainingNote says which pools are kept for live sessions ("" for none).
func drainingNote(draining map[string]int) string {
	if len(draining) == 0 {
		return ""
	}
	var kept []string
	for _, pool := range slices.Sorted(maps.Keys(draining)) {
		kept = append(kept, fmt.Sprintf("%s (%d live sessions)", pool, draining[pool]))
	}
	return "kept until their sessions end: " + strings.Join(kept, ", ")
}

// applyClassPool applies one class's pool and policy, returning what is wrong with it, or "".
func (r *WorkspaceReconciler) applyClassPool(ctx context.Context, ws *platformv1beta1.Workspace, base string,
	class *platformv1beta1.SandboxClass, source *unstructured.Unstructured) string {
	spec := class.Spec.Substrate
	replicas := r.Substrate.WorkerReplicas
	if spec.WorkerReplicas > 0 {
		replicas = int64(spec.WorkerReplicas)
	}
	name := substrate.ClassPoolName(base, class.Name)
	pool, err := substrate.BuildClassWorkerPool(ws.Namespace, name, substrate.PoolClass{
		Name: class.Name, SandboxClass: spec.SandboxClass, Config: spec.SandboxConfig, WorkerImage: spec.WorkerImage,
	}, source, replicas)
	if err != nil {
		return err.Error()
	}
	if err := r.Applier.Apply(ctx, pool, ws); err != nil {
		return fmt.Sprintf("applying WorkerPool %s: %v", name, err)
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(substrate.WorkerPoolGVK)
	if err := r.Get(ctx, client.ObjectKeyFromObject(pool), live); err != nil {
		return fmt.Sprintf("reading WorkerPool %s: %v", name, err)
	}
	policy := netpolicy.BuildWorkerPoolNetworkPolicy(ws.Namespace, name, substrate.WorkerPoolSelector(live), r.Kagent.namespace(), r.Substrate.namespace())
	if err := r.Applier.Apply(ctx, policy, ws); err != nil {
		return fmt.Sprintf("applying %s: %v", policy.Name, err)
	}
	if ready, msg := substrate.WorkerPoolReady(live); !ready {
		return fmt.Sprintf("WorkerPool %s: %s", name, msg)
	}
	return ""
}

// pruneClassPools deletes this Workspace's class pools (and their policies) for classes no agent
// here names, except pools a live session still runs in (draining), returning what failed, or "".
func (r *WorkspaceReconciler) pruneClassPools(ctx context.Context, ws *platformv1beta1.Workspace, base string, named map[string]bool, draining map[string]int) string {
	pools := &unstructured.UnstructuredList{}
	pools.SetGroupVersionKind(substrate.WorkerPoolGVK.GroupVersion().WithKind("WorkerPoolList"))
	if err := r.List(ctx, pools, client.InNamespace(ws.Namespace), client.HasLabels{substrate.SandboxClassLabel}); err != nil {
		return "listing class WorkerPools: " + err.Error()
	}
	var failed []string
	for i := range pools.Items {
		pool := &pools.Items[i]
		class := pool.GetLabels()[substrate.SandboxClassLabel]
		if (named[class] && pool.GetName() == substrate.ClassPoolName(base, class)) || draining[pool.GetName()] > 0 {
			continue
		}
		if !metav1.IsControlledBy(pool, ws) {
			continue
		}
		policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: ws.Namespace, Name: netpolicy.WorkerPoolPolicyName(pool.GetName())}}
		for _, obj := range []client.Object{pool, policy} {
			if err := r.Delete(ctx, obj); client.IgnoreNotFound(err) != nil {
				failed = append(failed, fmt.Sprintf("deleting %s: %v", obj.GetName(), err))
			}
		}
	}
	return strings.Join(failed, "; ")
}

// ensureCredentialPolicy merges (or, with admit=false, removes) the namespace in Substrate's
// credential-provider policy ConfigMap, under this reconciler's own field manager; the chart's
// Helm release and this operator co-write the same key, and each rewrite is a full re-merge, so
// the two converge. When the file changes and RestartCredentialProvider is set, the provider's pod
// template is re-pinned with the new hash so it reloads.
func (r *WorkspaceReconciler) ensureCredentialPolicy(ctx context.Context, namespace string, admit bool) error {
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{Namespace: r.Substrate.namespace(), Name: substrate.CredentialPolicyConfigMap}
	if err := r.Get(ctx, key, cm); err != nil {
		if apierrors.IsNotFound(err) && !admit {
			return nil
		}
		return fmt.Errorf("reading %s: %w", key, err)
	}
	policy, err := substrate.ParseCredentialPolicy(cm.Data[substrate.CredentialPolicyKey])
	if err != nil {
		return err
	}
	var changed bool
	if admit {
		changed = policy.Ensure(namespace)
	} else {
		changed = policy.Remove(namespace)
	}
	if !changed {
		return nil
	}
	rendered := policy.Marshal()
	patch := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": cm.Name, "namespace": cm.Namespace},
		"data":     map[string]any{substrate.CredentialPolicyKey: rendered},
	}}
	if err := r.Patch(ctx, patch, client.Apply, //nolint:staticcheck // see labelNamespace
		client.FieldOwner(workspaceFieldManager), client.ForceOwnership); err != nil {
		return fmt.Errorf("writing %s: %w", key, err)
	}
	if !r.Substrate.RestartCredentialProvider {
		return nil
	}
	deploy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": substrate.CredentialProviderDeployment, "namespace": cm.Namespace},
		"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
			"annotations": map[string]any{credentialPolicyHashAnnotation: substrate.Hash(rendered)},
		}}},
	}}
	err = r.Patch(ctx, deploy, client.Apply, //nolint:staticcheck // see labelNamespace
		client.FieldOwner(workspaceFieldManager), client.ForceOwnership)
	return client.IgnoreNotFound(err)
}

func (r *WorkspaceReconciler) reconcileDelete(ctx context.Context, ws *platformv1beta1.Workspace) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(ws, workspaceFinalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.ensureCredentialPolicy(ctx, ws.Namespace, false); err != nil {
		return ctrl.Result{}, err
	}
	// Drop the tenant label by applying an empty label set under our manager: SSA removes the
	// fields this manager owned and now omits.
	patch := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": ws.Namespace},
	}}
	if err := r.Patch(ctx, patch, client.Apply, //nolint:staticcheck // see labelNamespace
		client.FieldOwner(workspaceFieldManager), client.ForceOwnership); client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(ws, workspaceFinalizer)
	return ctrl.Result{}, r.Update(ctx, ws)
}

func (r *WorkspaceReconciler) workspacesInNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.workspaceRequests(ctx, client.InNamespace(obj.GetNamespace()))
}

func (r *WorkspaceReconciler) allWorkspaces(ctx context.Context, _ client.Object) []reconcile.Request {
	return r.workspaceRequests(ctx)
}

func (r *WorkspaceReconciler) workspaceRequests(ctx context.Context, opts ...client.ListOption) []reconcile.Request {
	var list platformv1beta1.WorkspaceList
	if err := r.List(ctx, &list, opts...); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
	}
	return reqs
}

// SetupWithManager watches Workspaces and re-enqueues them when their Tenant changes (quota edits).
func (r *WorkspaceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.Workspace{}).
		Named("workspace").
		Watches(&platformv1beta1.Tenant{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			var list platformv1beta1.WorkspaceList
			if err := r.List(ctx, &list, client.MatchingFields{IndexWorkspaceByTenantRef: obj.GetName()}); err != nil {
				return nil
			}
			reqs := make([]reconcile.Request, 0, len(list.Items))
			for i := range list.Items {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
			}
			return reqs
		}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// An agent naming a SandboxClass arriving or going changes which class pools the
		// namespace needs; its status updates do not.
		Watches(&platformv1beta1.ManagedAgent{}, handler.EnqueueRequestsFromMapFunc(r.workspacesInNamespace),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				ma, ok := obj.(*platformv1beta1.ManagedAgent)
				return ok && ma.Spec.Sandbox.ClassName != ""
			}), predicate.GenerationChangedPredicate{})).
		// So does a sandbox service on a class (className is immutable: create and delete only).
		Watches(&platformv1beta1.SandboxService{}, handler.EnqueueRequestsFromMapFunc(r.workspacesInNamespace),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				ss, ok := obj.(*platformv1beta1.SandboxService)
				return ok && ss.Spec.ClassName != ""
			}), predicate.GenerationChangedPredicate{})).
		// A session ending, or going, is what lets a draining pool go.
		Watches(&platformv1beta1.AgentSession{}, handler.EnqueueRequestsFromMapFunc(r.workspacesInNamespace),
			builder.WithPredicates(predicate.Funcs{
				CreateFunc:  func(event.CreateEvent) bool { return false },
				GenericFunc: func(event.GenericEvent) bool { return false },
				DeleteFunc: func(e event.DeleteEvent) bool {
					s, ok := e.Object.(*platformv1beta1.AgentSession)
					return ok && s.Status.WorkerPool != ""
				},
				UpdateFunc: func(e event.UpdateEvent) bool {
					old, okOld := e.ObjectOld.(*platformv1beta1.AgentSession)
					s, ok := e.ObjectNew.(*platformv1beta1.AgentSession)
					return okOld && ok && s.Status.WorkerPool != "" && (old.Status.EndedAt == nil) != (s.Status.EndedAt == nil)
				},
			})).
		// A class becoming Ready is what lets its pools be created.
		Watches(&platformv1beta1.SandboxClass{}, handler.EnqueueRequestsFromMapFunc(r.allWorkspaces)).
		Complete(r)
}
