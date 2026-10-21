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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/memory"
)

// M20's MemoryBinding condition taxonomy — unexported consts local to this controller,
// matching ToolBinding's own precedent (conditionToolBindingBound/CredentialReady): specific
// to MemoryBinding, not the six-facet ManagedAgent taxonomy common_types.go's Condition* set
// serves. QuotaHealthy is Degraded-style — see setAggregateReady's own doc for why it never
// blocks the aggregate Ready.
const (
	conditionMemoryBindingProvisioned     = "Provisioned"
	conditionMemoryBindingCredentialReady = "CredentialReady"
	conditionMemoryBindingQuotaHealthy    = "QuotaHealthy"
)

// memoryBindingRequeueInterval is this controller's usage-poll heartbeat (also the retry
// cadence for a class/provider that isn't resolvable yet) — there is no watch on the
// provider's own storage, matching every other "poll an external system" controller in this
// codebase (e.g. sessionMeteringRequeueInterval).
const (
	memoryBindingRequeueInterval = 60 * time.Second
	// memoryBindingProvisioningRequeue polls a backend that reports memory.ErrProvisioning.
	memoryBindingProvisioningRequeue = 15 * time.Second
)

// memoryCredentialSecretName is the deterministic name of a MemoryBinding's own projected
// credential Secret — "<binding>-memory" per the M20 plan's own naming.
func memoryCredentialSecretName(mb *platformv1beta1.MemoryBinding) string {
	return mb.Name + "-memory"
}

// MemoryBindingReconciler reconciles a MemoryBinding: resolves its MemoryClassRef, re-checks
// residency (the webhook already denies a conflicting binding at admission — this is the
// ongoing check for a Tenant/Workspace/MemoryClass residency that changes AFTER creation),
// provisions its own least-privilege schema/role via the resolved memory.Provisioner exactly
// once, projects the resulting credential into a Secret, polls usage against quota, and
// (when MemoryMCPServiceName is set) wires a per-binding RemoteMCPServer so the bound agent
// can reach cmd/memory-mcp as an ordinary MCP tool.
type MemoryBindingReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// MemoryMCPServiceName/MemoryMCPServiceNamespace locate the shared memory-mcp Service
	// every MemoryBinding's own per-binding RemoteMCPServer points at. Both empty disables
	// MCP tool wiring entirely (finalizer/provisioning/quota logic is unaffected) — the
	// same "nil optional dependency degrades gracefully" convention as
	// ModelArtifactReconciler.Runner being nil-able.
	MemoryMCPServiceName      string
	MemoryMCPServiceNamespace string

	// KagentAPI is the kagent API version the memory-mcp RemoteMCPServer is rendered at.
	KagentAPI kagent.API
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=memorybindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=memorybindings/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=memorybindings/finalizers,verbs=update
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=memoryclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=kagent.dev;api.kagent.dev,resources=remotemcpservers,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=kaito.sh,resources=ragengines,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=workspaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=tenants,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete

func (r *MemoryBindingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	mb := &platformv1beta1.MemoryBinding{}
	if err := r.Get(ctx, req.NamespacedName, mb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !mb.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, mb)
	}

	if !controllerutil.ContainsFinalizer(mb, platformv1beta1.Finalizer) {
		controllerutil.AddFinalizer(mb, platformv1beta1.Finalizer)
		if err := r.Update(ctx, mb); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	class := &platformv1beta1.MemoryClass{}
	if err := r.Get(ctx, client.ObjectKey{Name: mb.Spec.MemoryClassRef}, class); err != nil {
		if apierrors.IsNotFound(err) {
			setCondition(&mb.Status.Conditions, mb.Generation, conditionMemoryBindingProvisioned,
				metav1.ConditionFalse, "ClassNotFound", fmt.Sprintf("MemoryClass %q not found", mb.Spec.MemoryClassRef))
			r.setAggregateReady(mb)
			if err := r.Status().Update(ctx, mb); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: memoryBindingRequeueInterval}, nil
		}
		return ctrl.Result{}, fmt.Errorf("resolving memoryClassRef %q: %w", mb.Spec.MemoryClassRef, err)
	}

	if err := r.checkResidency(ctx, mb, class); err != nil {
		setCondition(&mb.Status.Conditions, mb.Generation, conditionMemoryBindingProvisioned,
			metav1.ConditionFalse, "ResidencyConflict", err.Error())
		r.setAggregateReady(mb)
		if err := r.Status().Update(ctx, mb); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: memoryBindingRequeueInterval}, nil
	}

	factory, ok := memory.Get(class.Spec.Provider)
	if !ok {
		setCondition(&mb.Status.Conditions, mb.Generation, conditionMemoryBindingProvisioned,
			metav1.ConditionFalse, "ProviderUnavailable", fmt.Sprintf("no memory.Provisioner registered for provider %q", class.Spec.Provider))
		r.setAggregateReady(mb)
		if err := r.Status().Update(ctx, mb); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: memoryBindingRequeueInterval}, nil
	}
	provisioner := factory()

	r.reconcileProvision(ctx, mb, class, provisioner)
	r.reconcileUsage(ctx, mb, class, provisioner)
	r.reconcileMCPTool(ctx, mb)
	r.setAggregateReady(mb)

	if err := r.Status().Update(ctx, mb); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	if conditionReason(mb.Status.Conditions, conditionMemoryBindingProvisioned) == "Provisioning" {
		// A backend still coming up (a KAITO RAGEngine pulling its image) is polled, not waited a minute for.
		return ctrl.Result{RequeueAfter: memoryBindingProvisioningRequeue}, nil
	}
	return ctrl.Result{RequeueAfter: memoryBindingRequeueInterval}, nil
}

// reconcileProvision calls provisioner.Provision exactly once — see memory.Provisioner's own
// doc for why a generated credential can't safely be re-requested once already recorded.
// Once mb.status already shows both a collection and a credentialSecret, this is a pure
// no-op (just re-asserts the True conditions) — no per-reconcile provider round-trip for a
// steady-state binding.
func (r *MemoryBindingReconciler) reconcileProvision(
	ctx context.Context, mb *platformv1beta1.MemoryBinding, class *platformv1beta1.MemoryClass, provisioner memory.Provisioner,
) {
	if mb.Status.Collection != "" && mb.Status.CredentialSecret != "" {
		setCondition(&mb.Status.Conditions, mb.Generation, conditionMemoryBindingProvisioned, metav1.ConditionTrue, "AlreadyProvisioned", "")
		setCondition(&mb.Status.Conditions, mb.Generation, conditionMemoryBindingCredentialReady, metav1.ConditionTrue, "AlreadyProjected", "")
		return
	}

	result, err := provisioner.Provision(ctx, class, mb)
	if err != nil {
		if errors.Is(err, memory.ErrProvisioning) {
			setCondition(&mb.Status.Conditions, mb.Generation, conditionMemoryBindingProvisioned, metav1.ConditionFalse, "Provisioning", err.Error())
			setCondition(&mb.Status.Conditions, mb.Generation, conditionMemoryBindingCredentialReady, metav1.ConditionFalse, "Provisioning", "")
			return
		}
		setCondition(&mb.Status.Conditions, mb.Generation, conditionMemoryBindingProvisioned, metav1.ConditionFalse, "ProvisionFailed", err.Error())
		return
	}
	mb.Status.Collection = result.Collection
	mb.Status.Provider = class.Spec.Provider
	mb.Status.Embedding = nil
	if e := result.Embedding; e != nil {
		mb.Status.Embedding = &platformv1beta1.MemoryBindingEmbedding{Endpoint: e.Endpoint, Model: e.Model, Dimension: e.Dimension}
	}
	setCondition(&mb.Status.Conditions, mb.Generation, conditionMemoryBindingProvisioned, metav1.ConditionTrue, "Provisioned", "")

	credName := memoryCredentialSecretName(mb)
	secret := &corev1.Secret{
		// TypeMeta MUST be set explicitly for a server-side APPLY of a typed struct — see
		// ToolBindingReconciler.reconcileCredential's identical, more-detailed comment on
		// this exact gotcha (found live, envtest, M13).
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: credName, Namespace: mb.Namespace},
		Data:       result.Credential,
	}
	if err := controllerutil.SetControllerReference(mb, secret, r.Scheme); err != nil {
		setCondition(&mb.Status.Conditions, mb.Generation, conditionMemoryBindingCredentialReady,
			metav1.ConditionFalse, "ApplyFailed", fmt.Sprintf("setting owner reference: %v", err))
		return
	}
	applier := NewApplier(r.Client, r.Scheme)
	if err := applier.Apply(ctx, secret, mb); err != nil {
		setCondition(&mb.Status.Conditions, mb.Generation, conditionMemoryBindingCredentialReady,
			metav1.ConditionFalse, "ApplyFailed", fmt.Sprintf("projecting credential secret: %v", err))
		return
	}
	mb.Status.CredentialSecret = credName
	setCondition(&mb.Status.Conditions, mb.Generation, conditionMemoryBindingCredentialReady, metav1.ConditionTrue, "SecretProjected", "")
}

// reconcileUsage polls provisioner.Usage against mb.spec.quota. A poll failure leaves the
// previous usage/QuotaHealthy reading in place rather than failing the whole reconcile — a
// transient provider outage degrading a stale-but-plausible usage reading beats spuriously
// flipping QuotaHealthy on every blip.
func (r *MemoryBindingReconciler) reconcileUsage(
	ctx context.Context, mb *platformv1beta1.MemoryBinding, class *platformv1beta1.MemoryClass, provisioner memory.Provisioner,
) {
	if mb.Status.Collection == "" {
		return
	}
	usage, err := provisioner.Usage(ctx, class, mb)
	if err != nil {
		return
	}
	now := metav1.Now()
	mb.Status.Usage = platformv1beta1.MemoryBindingUsage{Vectors: usage.Vectors, Bytes: usage.Bytes, LastMeasured: &now}

	var reasons []string
	if q := mb.Spec.Quota; q != nil {
		if q.MaxVectors != nil && usage.Vectors > *q.MaxVectors {
			reasons = append(reasons, fmt.Sprintf("vectors %d exceeds maxVectors %d", usage.Vectors, *q.MaxVectors))
		}
		if q.MaxBytes != nil && usage.Bytes > q.MaxBytes.Value() {
			reasons = append(reasons, fmt.Sprintf("bytes %d exceeds maxBytes %s", usage.Bytes, q.MaxBytes.String()))
		}
	}
	if len(reasons) == 0 {
		setCondition(&mb.Status.Conditions, mb.Generation, conditionMemoryBindingQuotaHealthy, metav1.ConditionTrue, "WithinQuota", "")
	} else {
		setCondition(&mb.Status.Conditions, mb.Generation, conditionMemoryBindingQuotaHealthy, metav1.ConditionFalse, "QuotaExceeded", strings.Join(reasons, "; "))
	}
}

// memoryMCPServerSuffix names a MemoryBinding's own per-binding RemoteMCPServer —
// "<binding>-memory-mcp", distinct from memoryCredentialSecretName's own "-memory" suffix
// (different Kinds, but kept visually distinct for anyone reading `kubectl get` output).
const memoryMCPServerSuffix = "-memory-mcp"

// reconcileMCPTool wires mb's own memory-mcp tool endpoint — a RemoteMCPServer whose URL is
// fully deterministic from mb's own (namespace, name) identity, sending the binding's own
// memory-mcp token (ensureMCPTokenSecret), which memory-mcp checks against the path.
// A no-op until MemoryMCPServiceName is configured, or until mb has actually finished
// provisioning (status.collection set) — wiring a tool for a binding with nothing behind it
// yet would just be an MCP server every one of whose calls errors. Best-effort and silent
// on failure (no condition, no error returned) rather than failing the whole reconcile: MCP
// tool wiring is a convenience on top of the binding's real job (owning storage), not
// something the plan's own condition taxonomy (Provisioned/CredentialReady/QuotaHealthy)
// has a slot for — a transient failure here simply retries on the next periodic reconcile,
// same as everything else in this loop.
func (r *MemoryBindingReconciler) reconcileMCPTool(ctx context.Context, mb *platformv1beta1.MemoryBinding) {
	if r.MemoryMCPServiceName == "" || mb.Status.Collection == "" {
		return
	}

	url := fmt.Sprintf("http://%s.%s.svc.cluster.local/mcp/%s/%s",
		r.MemoryMCPServiceName, r.MemoryMCPServiceNamespace, mb.Namespace, mb.Name)
	tokenSecret, err := r.ensureMCPTokenSecret(ctx, mb)
	if err != nil {
		return
	}
	server, err := kagent.BuildRemoteMCPServer(r.KagentAPI, mb.Namespace, mb.Name+memoryMCPServerSuffix,
		fmt.Sprintf("Memory MCP tool for MemoryBinding %s/%s", mb.Namespace, mb.Name), url, tokenSecret)
	if err != nil {
		return
	}
	if err := controllerutil.SetControllerReference(mb, server, r.Scheme); err != nil {
		return
	}
	_ = NewApplier(r.Client, r.Scheme).Apply(ctx, server, mb)
}

// ensureMCPTokenSecret keeps the binding's memory-mcp token: a random bearer, generated once and
// kept across reconciles, in a Secret named memory.MCPTokenSecretName(mb.Name) in the
// kagent.BearerHeaderSecretData shape. memory-mcp checks it on every call, so knowing a binding's
// path is not enough to read its memory (every caller memory-mcp admits — kagent, the guardians,
// Substrate's egress gateway — is shared across tenants); the binding's RemoteMCPServer sends
// it, and a sandboxed harness bound to that server receives it as TOOL_<NAME>_TOKEN.
func (r *MemoryBindingReconciler) ensureMCPTokenSecret(ctx context.Context, mb *platformv1beta1.MemoryBinding) (string, error) {
	name := memory.MCPTokenSecretName(mb.Name)
	existing := &corev1.Secret{}
	switch err := r.Get(ctx, client.ObjectKey{Namespace: mb.Namespace, Name: name}, existing); {
	case err == nil && len(existing.Data[kagent.RemoteMCPServerCredentialKey]) > 0:
		return name, nil
	case err != nil && !apierrors.IsNotFound(err):
		return "", err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generating memory-mcp token: %w", err)
	}
	secret := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: mb.Namespace},
		Data:       kagent.BearerHeaderSecretData([]byte(hex.EncodeToString(raw))),
	}
	if err := controllerutil.SetControllerReference(mb, secret, r.Scheme); err != nil {
		return "", err
	}
	if err := NewApplier(r.Client, r.Scheme).Apply(ctx, secret, mb); err != nil {
		return "", err
	}
	return name, nil
}

// setAggregateReady computes the Ready condition from Provisioned/CredentialReady alone.
// QuotaHealthy is deliberately excluded — Degraded-style, matching phase.go's own
// established "a condition that flags something needing attention must never make an
// otherwise-working object read as broken" convention (the same reasoning
// ConditionTelemetryReady's own exclusion from ManagedAgent's Ready aggregation documents):
// a binding over quota is still fully usable for reads, and blocking Ready on it would make
// every OTHER consumer of this binding's own readiness (a future memory-mcp health check,
// `kubectl wait`) see a false negative for a condition that isn't actually blocking traffic.
func (r *MemoryBindingReconciler) setAggregateReady(mb *platformv1beta1.MemoryBinding) {
	ready := conditionStatus(mb.Status.Conditions, conditionMemoryBindingProvisioned) == metav1.ConditionTrue &&
		conditionStatus(mb.Status.Conditions, conditionMemoryBindingCredentialReady) == metav1.ConditionTrue
	if ready {
		setCondition(&mb.Status.Conditions, mb.Generation, platformv1beta1.ConditionReady, metav1.ConditionTrue, "Ready", "")
	} else {
		setCondition(&mb.Status.Conditions, mb.Generation, platformv1beta1.ConditionReady, metav1.ConditionFalse, "NotReady", "")
	}
}

// checkResidency re-checks what the MemoryBinding webhook already denies at admission: a
// non-empty class residency must match the binding's own namespace's Tenant residency (via
// the Workspace bound to that namespace — see ManagedAgentCustomDefaulter.
// inferTenantFromWorkspace's identical lookup, which this mirrors). An ambiguous or missing
// Workspace/Tenant binding is not this check's problem to solve, matching that same
// precedent's own "not this webhook's problem" reasoning — it returns nil (no conflict
// detected), not an error, in every case where the chain can't be resolved unambiguously.
func (r *MemoryBindingReconciler) checkResidency(ctx context.Context, mb *platformv1beta1.MemoryBinding, class *platformv1beta1.MemoryClass) error {
	if class.Spec.Residency == "" {
		return nil
	}
	var workspaces platformv1beta1.WorkspaceList
	if err := r.List(ctx, &workspaces, client.InNamespace(mb.Namespace)); err != nil {
		return fmt.Errorf("listing workspaces: %w", err)
	}
	if len(workspaces.Items) != 1 || workspaces.Items[0].Spec.TenantRef == "" {
		return nil
	}
	tenantRef := workspaces.Items[0].Spec.TenantRef
	tenant := &platformv1beta1.Tenant{}
	if err := r.Get(ctx, client.ObjectKey{Name: tenantRef}, tenant); err != nil {
		return nil
	}
	if tenant.Spec.Residency != "" && tenant.Spec.Residency != class.Spec.Residency {
		return fmt.Errorf("tenant %q residency %q conflicts with MemoryClass %q residency %q",
			tenantRef, tenant.Spec.Residency, class.Name, class.Spec.Residency)
	}
	return nil
}

// reconcileDelete deprovisions mb's own schema/role ONLY when its resolved class opts into
// ReclaimPolicy=Delete — Retain (the default) leaves the data, matching MemoryClassSpec.
// ReclaimPolicy's own doc. A Deprovision call that itself errors blocks finalizer removal
// (the user explicitly opted into data loss on delete; silently leaking the schema instead
// would violate that): unlike ToolBinding's own "fails safely, proceed anyway" precedent for
// a field-scoped patch, an unreclaimed schema is a real, if minor, resource leak the retry
// loop should keep trying to fix. A dangling memoryClassRef (the class itself is gone) is
// the one case treated as best-effort-and-proceed: at that point there is no reclaimPolicy
// left to honor, and blocking deletion forever on an impossible lookup would repeat the
// exact stuck-finalizer failure mode ManagedAgentCustomValidator's own deletion-timestamp
// exemption was added to avoid.
func (r *MemoryBindingReconciler) reconcileDelete(ctx context.Context, mb *platformv1beta1.MemoryBinding) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(mb, platformv1beta1.Finalizer) {
		return ctrl.Result{}, nil
	}

	if mb.Status.Collection != "" {
		class := &platformv1beta1.MemoryClass{}
		if err := r.Get(ctx, client.ObjectKey{Name: mb.Spec.MemoryClassRef}, class); err == nil {
			if class.Spec.ReclaimPolicy == platformv1beta1.MemoryReclaimPolicyDelete {
				if factory, ok := memory.Get(class.Spec.Provider); ok {
					if err := factory().Deprovision(ctx, class, mb); err != nil {
						return ctrl.Result{}, fmt.Errorf("deprovisioning: %w", err)
					}
				}
			}
		}
	}

	controllerutil.RemoveFinalizer(mb, platformv1beta1.Finalizer)
	if err := r.Update(ctx, mb); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *MemoryBindingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.MemoryBinding{}).
		Named("memorybinding").
		Complete(r)
}
