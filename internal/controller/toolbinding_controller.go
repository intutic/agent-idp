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
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1alpha1 "github.com/ishangupta-ds/agent-idp/api/v1alpha1"
	"github.com/ishangupta-ds/agent-idp/pkg/kagent"
)

// M13's ToolBinding condition taxonomy — unexported consts local to this controller, not
// promoted to common_types.go's shared Condition* set, per the tenant_controller.go
// precedent (conditionLiteLLMTeamReady): these are specific to ToolBinding, not the
// six-facet ManagedAgent taxonomy those constants serve.
const (
	conditionToolBindingBound           = "Bound"
	conditionToolBindingCredentialReady = "CredentialReady"
)

// ToolBinding.spec.toolRef.kind enum values (mirroring ToolBindingToolRef's CRD marker) —
// named here so the three call sites that switch on them don't repeat the string literal.
const (
	toolRefKindRemoteMCPServer = "RemoteMCPServer"
	toolRefKindMCPServer       = "MCPServer"
	toolRefKindService         = "Service"
)

// toolBindingRequeueInterval is how often a ToolBinding is re-reconciled to pick up
// rotation of its source credential Secret — there is no watch on arbitrary user Secrets
// (this operator does not register a global Secret watch), so periodic re-sync is how
// rotation propagates, matching every other controller's no-.Owns()/.Watches() convention.
const toolBindingRequeueInterval = 30 * time.Second

// credentialSecretSuffix names the operator-owned Secret projected from a ToolBinding's
// spec.secretRef, per binding: "tb-<toolbinding-name>-cred".
const credentialSecretPrefix = "tb-"
const credentialSecretSuffix = "-cred"

// ToolBindingReconciler reconciles a ToolBinding: resolves spec.agentRef (the binding's
// ManagedAgent must exist), brokers the tool's credential per spec.credentialSource, and —
// for spec.toolRef.kind=RemoteMCPServer — SSA-patches JUST spec.headersFrom on the
// EXISTING kagent RemoteMCPServer object named spec.toolRef.name, claiming ownership of
// that one field only (see pkg/kagent.BuildRemoteMCPServerCredentialPatch's doc for why a
// ToolBinding cannot construct a full RemoteMCPServer object: its schema has no url/
// description, and a ToolBinding brokers credentials FOR an existing tool resource per its
// own doc comment, rather than provisioning the tool resource itself).
type ToolBindingReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=toolbindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=toolbindings/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=toolbindings/finalizers,verbs=update
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=managedagents,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kagent.dev,resources=remotemcpservers,verbs=get;list;watch;patch

// Reconcile converges a ToolBinding's credential brokering (and, for RemoteMCPServer
// targets, the adopted headersFrom patch) to spec.
func (r *ToolBindingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	tb := &platformv1alpha1.ToolBinding{}
	if err := r.Get(ctx, req.NamespacedName, tb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !tb.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, tb)
	}

	if !controllerutil.ContainsFinalizer(tb, platformv1alpha1.Finalizer) {
		controllerutil.AddFinalizer(tb, platformv1alpha1.Finalizer)
		if err := r.Update(ctx, tb); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	if err := r.reconcileBound(ctx, tb); err != nil {
		tb.Status.ObservedGeneration = tb.Generation
		if statusErr := r.Status().Update(ctx, tb); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, err
	}

	r.reconcileCredential(ctx, tb)

	tb.Status.ObservedGeneration = tb.Generation
	if err := r.Status().Update(ctx, tb); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: toolBindingRequeueInterval}, nil
}

// reconcileBound resolves spec.agentRef and, for toolRef.kind=RemoteMCPServer/Service,
// confirms the referenced tool resource exists — setting conditionToolBindingBound
// accordingly. A missing agent or tool resource is not an error returned to the caller
// (the binding may simply be waiting for its dependencies to land): the condition alone
// carries the signal, and the reconcile loop's periodic resync will pick it up once the
// dependency appears.
func (r *ToolBindingReconciler) reconcileBound(ctx context.Context, tb *platformv1alpha1.ToolBinding) error {
	ma := &platformv1alpha1.ManagedAgent{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: tb.Namespace, Name: tb.Spec.AgentRef}, ma); err != nil {
		if apierrors.IsNotFound(err) {
			setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingBound,
				metav1.ConditionFalse, "AgentNotFound", fmt.Sprintf("ManagedAgent %q not found", tb.Spec.AgentRef))
			return nil
		}
		return fmt.Errorf("resolving agentRef %q: %w", tb.Spec.AgentRef, err)
	}

	switch tb.Spec.ToolRef.Kind {
	case toolRefKindService:
		svc := &corev1.Service{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: tb.Namespace, Name: tb.Spec.ToolRef.Name}, svc); err != nil {
			if apierrors.IsNotFound(err) {
				setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingBound,
					metav1.ConditionFalse, "ToolNotFound", fmt.Sprintf("Service %q not found", tb.Spec.ToolRef.Name))
				return nil
			}
			return fmt.Errorf("resolving Service toolRef %q: %w", tb.Spec.ToolRef.Name, err)
		}
	case toolRefKindRemoteMCPServer, toolRefKindMCPServer:
		gvk := kagent.RemoteMCPServerGVK
		if tb.Spec.ToolRef.Kind == toolRefKindMCPServer {
			// kmcp's MCPServer CRD is deliberately not vendored for envtest (see
			// test/crds/external/README.md's M13 row) — an existence check against the
			// real cluster API server still works fine outside envtest; only the local
			// test lane is affected, and no M13 fixture exercises this kind.
			gvk = kagent.RemoteMCPServerGVK.GroupVersion().WithKind(toolRefKindMCPServer)
		}
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		if err := r.Get(ctx, client.ObjectKey{Namespace: tb.Namespace, Name: tb.Spec.ToolRef.Name}, u); err != nil {
			if apierrors.IsNotFound(err) {
				setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingBound,
					metav1.ConditionFalse, "ToolNotFound", fmt.Sprintf("%s %q not found", tb.Spec.ToolRef.Kind, tb.Spec.ToolRef.Name))
				return nil
			}
			return fmt.Errorf("resolving %s toolRef %q: %w", tb.Spec.ToolRef.Kind, tb.Spec.ToolRef.Name, err)
		}
	}

	setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingBound, metav1.ConditionTrue, "Bound", "")
	return nil
}

// reconcileCredential brokers tb's credential per spec.credentialSource. Errors are
// reported via conditionToolBindingCredentialReady, not returned — a credential-projection
// failure should not block Bound from reporting accurately, and re-tries naturally on the
// next periodic resync.
func (r *ToolBindingReconciler) reconcileCredential(ctx context.Context, tb *platformv1alpha1.ToolBinding) {
	switch tb.Spec.CredentialSource {
	case "spiffe":
		// M21 (SPIFFE via SPIRE) fills this in — see the master plan's D15/M21 for why
		// "deferred" is not "broken": Unknown, never False, so an agent otherwise waiting
		// only on this binding does not read as failed.
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
			metav1.ConditionUnknown, "SpiffeDeferred", "spiffe credential brokering lands in M21")
		return
	case "external":
		// M17 (External Secrets Operator) fills this in.
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
			metav1.ConditionUnknown, "ExternalSecretsDeferred", "credentialSource=external lands in M17")
		return
	}

	if tb.Spec.SecretRef == "" {
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
			metav1.ConditionFalse, "SecretMissing", "credentialSource=secret requires spec.secretRef")
		return
	}

	source := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: tb.Namespace, Name: tb.Spec.SecretRef}, source); err != nil {
		reason := "SecretMissing"
		msg := err.Error()
		if apierrors.IsNotFound(err) {
			msg = fmt.Sprintf("Secret %q not found", tb.Spec.SecretRef)
		}
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady, metav1.ConditionFalse, reason, msg)
		return
	}
	value, ok := source.Data[kagent.RemoteMCPServerCredentialKey]
	if !ok {
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
			metav1.ConditionFalse, "SecretMissing",
			fmt.Sprintf("Secret %q has no %q key", tb.Spec.SecretRef, kagent.RemoteMCPServerCredentialKey))
		return
	}

	credName := credentialSecretName(tb)
	projected := &corev1.Secret{
		// TypeMeta MUST be set explicitly here — unlike Get/Create/Update, a server-side
		// APPLY patch through a TYPED client-go struct serializes apiVersion/kind straight
		// from the object's own TypeMeta (never inferred from the scheme the way other
		// typed operations do); omitting it fails with "invalid object type: /, Kind="
		// (found live, envtest, M13). Applier's own doc scopes it to unstructured
		// third-party objects for exactly this class of typed-struct footgun — this is the
		// one place in the codebase applying a typed core/v1 object, so the workaround
		// lives here rather than forcing every Applier caller to think about it.
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: credName, Namespace: tb.Namespace},
		Data:       map[string][]byte{kagent.RemoteMCPServerCredentialKey: value},
	}
	if err := controllerutil.SetControllerReference(tb, projected, r.Scheme); err != nil {
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
			metav1.ConditionFalse, "ApplyFailed", fmt.Sprintf("setting owner reference: %v", err))
		return
	}
	applier := NewApplier(r.Client, r.Scheme)
	if err := applier.Apply(ctx, projected, tb); err != nil {
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
			metav1.ConditionFalse, "ApplyFailed", fmt.Sprintf("projecting credential secret: %v", err))
		return
	}
	tb.Status.CredentialSecret = credName
	tb.Status.ChildResources = []platformv1alpha1.ChildResourceStatus{
		{Kind: "Secret", Name: credName, Ready: true},
	}

	if tb.Spec.ToolRef.Kind == toolRefKindRemoteMCPServer {
		patch, err := kagent.BuildRemoteMCPServerCredentialPatch(tb.Namespace, tb.Spec.ToolRef.Name, credName)
		if err != nil {
			setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
				metav1.ConditionFalse, "ApplyFailed", fmt.Sprintf("building RemoteMCPServer patch: %v", err))
			return
		}
		// Deliberately no ownerRef here: this operator co-owns only spec.headersFrom on an
		// object it does NOT create (see the type doc above) — SetControllerReference would
		// be wrong (and would fail outright once the RemoteMCPServer already has a
		// different controller owner, e.g. a future MCP-catalog controller).
		if err := applier.Apply(ctx, patch, nil); err != nil {
			setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
				metav1.ConditionFalse, "ApplyFailed", fmt.Sprintf("patching RemoteMCPServer %q: %v", tb.Spec.ToolRef.Name, err))
			return
		}
		tb.Status.ChildResources = append(tb.Status.ChildResources,
			platformv1alpha1.ChildResourceStatus{Kind: toolRefKindRemoteMCPServer, Name: tb.Spec.ToolRef.Name, Ready: true})
	}

	setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady, metav1.ConditionTrue, "SecretProjected", "")
}

func (r *ToolBindingReconciler) reconcileDelete(ctx context.Context, tb *platformv1alpha1.ToolBinding) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(tb, platformv1alpha1.Finalizer) {
		return ctrl.Result{}, nil
	}

	// The projected credential Secret is owner-ref garbage collected (SetControllerReference
	// above) — nothing to delete explicitly. The RemoteMCPServer headersFrom patch is left
	// in place deliberately: removing just our field-owned slice entry on delete would
	// require a read-modify-write against an object we don't fully own, and a stale header
	// pointing at a Secret that's about to be GC'd fails safely (the MCP call errors on next
	// use, which is the correct fail-closed behavior — better than racing a field-scoped
	// SSA removal against the owner Secret's GC).
	controllerutil.RemoveFinalizer(tb, platformv1alpha1.Finalizer)
	if err := r.Update(ctx, tb); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// credentialSecretName is the deterministic name of the projected credential Secret for tb.
func credentialSecretName(tb *platformv1alpha1.ToolBinding) string {
	return credentialSecretPrefix + tb.Name + credentialSecretSuffix
}

// SetupWithManager sets up the controller with the Manager.
func (r *ToolBindingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.ToolBinding{}).
		Named("toolbinding").
		Complete(r)
}
