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
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/utcp"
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
	toolRefKindUTCP            = platformv1beta1.ToolKindUTCP
)

// toolBindingRequeueInterval is how often a ToolBinding is re-reconciled to pick up
// rotation of its source credential Secret. There is no watch on arbitrary user Secrets
// (this operator registers no cluster-wide Secret informer), so periodic re-sync is how
// rotation propagates. The convention: first-party kinds are watched wherever a poll would
// be wrong — a ManagedAgent's AgentCard, the agents pinned to a ModelPool, a Tenant's
// Workspaces, the telemetry rendering — and a poll is kept only for objects this operator
// neither owns nor can cheaply watch, like a user's Secret.
const toolBindingRequeueInterval = 30 * time.Second

// credentialSecretSuffix names the operator-owned Secret projected from a ToolBinding's
// spec.secretRef, per binding: "tb-<toolbinding-name>-cred". credentialSource=external
// (M17) reuses this exact name as its ExternalSecret's own target Secret name — see
// reconcileExternalCredential's doc for why no separate copy step is needed there.
const credentialSecretPrefix = "tb-"
const credentialSecretSuffix = "-cred"

// defaultSecretStoreRef is credentialSource=external's default SecretStore name when
// spec.externalRef.secretStoreRef is empty — MUST match
// charts/agent-idp/values.yaml's externalSecrets.storeName default exactly (kept in sync
// by hand, matching this codebase's existing manual-mirror convention for names shared
// between Go code and chart values, e.g. pkg/gateway's gatewayName default).
const defaultSecretStoreRef = "agentidp-secret-store"

// toolBindingFieldManager is the SSA field manager for the one-field patches this reconciler
// applies to RemoteMCPServers it does NOT create (headersFrom for secret/external, url for
// spiffe). Deliberately distinct from platformv1beta1.FieldManager, which Applier uses for
// every other operator apply: under a shared manager, a headersFrom-only apply against a
// RemoteMCPServer that MemoryBindingReconciler created with that same manager would tell the
// API server this manager no longer wants description/url, and remove them.
const toolBindingFieldManager = platformv1beta1.FieldManager + "-toolbinding"

// ToolBindingReconciler reconciles a ToolBinding: resolves spec.agentRef (the binding's
// ManagedAgent must exist), brokers the tool's credential per spec.credentialSource, and —
// for spec.toolRef.kind=RemoteMCPServer — SSA-patches JUST spec.headersFrom (or, for
// credentialSource=spiffe, JUST spec.url — see reconcileSpiffeCredential) on the
// EXISTING kagent RemoteMCPServer object named spec.toolRef.name, claiming ownership of
// that one field only (see pkg/kagent.BuildRemoteMCPServerCredentialPatch's doc for why a
// ToolBinding cannot construct a full RemoteMCPServer object: its schema has no url/
// description, and a ToolBinding brokers credentials FOR an existing tool resource per its
// own doc comment, rather than provisioning the tool resource itself).
type ToolBindingReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// GatewayName/GatewayNamespace name the shared agentgateway Gateway credentialSource=spiffe
	// routes attach to (the same pair GatewayReconciler uses). Empty GatewayName means the
	// traffic plane is disabled, which leaves spiffe bindings CredentialReady=False.
	GatewayName      string
	GatewayNamespace string

	// KagentAPI is the kagent API version RemoteMCPServer objects are read and patched at
	// (zero = v1alpha2; the headersFrom and url fields are identical in v1alpha3).
	KagentAPI kagent.API

	// HTTPClient fetches UTCP manuals (toolRef.kind UTCP); nil uses a 15 s-timeout client.
	HTTPClient *http.Client
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=toolbindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=toolbindings/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=toolbindings/finalizers,verbs=update
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=managedagents,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kagent.dev;api.kagent.dev,resources=remotemcpservers,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=external-secrets.io,resources=externalsecrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agentgateway.dev,resources=agentgatewaybackends;agentgatewaypolicies,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;update;patch

// Reconcile converges a ToolBinding's credential brokering (and, for RemoteMCPServer
// targets, the adopted headersFrom patch) to spec.
func (r *ToolBindingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	tb := &platformv1beta1.ToolBinding{}
	if err := r.Get(ctx, req.NamespacedName, tb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !tb.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, tb)
	}

	if !controllerutil.ContainsFinalizer(tb, platformv1beta1.Finalizer) {
		controllerutil.AddFinalizer(tb, platformv1beta1.Finalizer)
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
func (r *ToolBindingReconciler) reconcileBound(ctx context.Context, tb *platformv1beta1.ToolBinding) error {
	ma := &platformv1beta1.ManagedAgent{}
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
		gvk := r.KagentAPI.RemoteMCPServerGVK()
		if tb.Spec.ToolRef.Kind == toolRefKindMCPServer {
			// kmcp's MCPServer CRD is deliberately not vendored for envtest (see
			// test/crds/external/README.md's M13 row) — an existence check against the
			// real cluster API server still works fine outside envtest; only the local
			// test lane is affected, and no M13 fixture exercises this kind.
			gvk = r.KagentAPI.RemoteMCPServerGVK().GroupVersion().WithKind(toolRefKindMCPServer)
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
	case toolRefKindUTCP:
		// A UTCP provider is a manual, not an object: Bound means the manual was fetched and
		// validated (http call templates only), and status.tools says what it declares. Every
		// requeue re-fetches, so a provider that adds a tool shows up within the interval.
		if tb.Spec.UTCP == nil {
			setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingBound, metav1.ConditionFalse, "ManualMissing", "spec.utcp.manualURL is required for toolRef.kind UTCP")
			return nil
		}
		manual, err := utcp.Fetch(ctx, r.HTTPClient, tb.Spec.UTCP.ManualURL, "")
		if err != nil {
			reason := "ManualUnreachable"
			if strings.Contains(err.Error(), "UTCP manual") && !strings.Contains(err.Error(), "fetching") && !strings.Contains(err.Error(), "reading") {
				reason = "ManualInvalid"
			}
			tb.Status.Tools = nil
			setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingBound, metav1.ConditionFalse, reason, err.Error())
			return nil
		}
		tb.Status.Tools = manual.ToolNames()
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingBound, metav1.ConditionTrue, "ManualFetched",
			fmt.Sprintf("UTCP manual %s declares %d tool(s)", tb.Spec.UTCP.ManualURL, len(manual.Tools)))
		return nil
	}

	tb.Status.Tools = nil
	setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingBound, metav1.ConditionTrue, "Bound", "")
	return nil
}

// reconcileCredential brokers tb's credential per spec.credentialSource. Errors are
// reported via conditionToolBindingCredentialReady, not returned — a credential-projection
// failure should not block Bound from reporting accurately, and re-tries naturally on the
// next periodic resync.
func (r *ToolBindingReconciler) reconcileCredential(ctx context.Context, tb *platformv1beta1.ToolBinding) {
	switch tb.Spec.CredentialSource {
	case "spiffe":
		r.reconcileSpiffeCredential(ctx, tb)
		return
	case "external":
		r.reconcileExternalCredential(ctx, tb)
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

	r.finishCredential(ctx, tb, credName, "SecretProjected")
}

// reconcileSpiffeCredential brokers tb's tool access via SPIFFE workload identity (M21):
// no credential material exists anywhere on this path. The operator fronts the tool's mTLS
// upstream (spec.spiffe.url) with an AgentgatewayBackend + a backend-TLS AgentgatewayPolicy
// (certificateSource=SPIFFE, verifySubjectAltNames=[spec.spiffe.serverID]) + an HTTPRoute on
// the shared Gateway, publishes the gateway URL as status.endpoint, and — for
// toolRef.kind=RemoteMCPServer — points the RemoteMCPServer's spec.url at it, so kagent's
// tool runtime calls the gateway in plaintext and the gateway calls the tool over mTLS.
//
// Scope, stated plainly: this is the backend leg only. The gateway's SVID is one identity
// per gateway Deployment, so the tool authenticates "the platform gateway", not the calling
// agent; the kagent->gateway leg stays plaintext because kagent's RemoteMCPServer has no
// client-certificate support and agentgateway's SPIFFE frontend mode would require one from
// every caller. Per-agent scoping remains the gateway route + binding-scoped path.
func (r *ToolBindingReconciler) reconcileSpiffeCredential(ctx context.Context, tb *platformv1beta1.ToolBinding) {
	fail := func(reason, msg string) {
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady, metav1.ConditionFalse, reason, msg)
	}
	if r.GatewayName == "" {
		fail("GatewayNotConfigured", "credentialSource=spiffe routes through agentgateway, which is not enabled for this operator")
		return
	}
	if tb.Spec.Spiffe == nil {
		fail("SpiffeMissing", "credentialSource=spiffe requires spec.spiffe")
		return
	}
	upstream, err := url.Parse(tb.Spec.Spiffe.URL)
	if err != nil || upstream.Scheme != "https" || upstream.Hostname() == "" {
		fail("InvalidUpstream", fmt.Sprintf("spec.spiffe.url %q is not an https URL", tb.Spec.Spiffe.URL))
		return
	}
	port := int64(443)
	if p := upstream.Port(); p != "" {
		if port, err = strconv.ParseInt(p, 10, 32); err != nil {
			fail("InvalidUpstream", fmt.Sprintf("spec.spiffe.url port %q: %v", p, err))
			return
		}
	}

	backend, policy, route, err := gateway.BuildSpiffeToolObjects(r.GatewayName, r.GatewayNamespace, tb.Namespace, tb.Name,
		upstream.Hostname(), int32(port), upstream.EscapedPath(), tb.Spec.Spiffe.ServerID)
	if err != nil {
		fail("ApplyFailed", err.Error())
		return
	}
	applier := NewApplier(r.Client, r.Scheme)
	for _, obj := range []*unstructured.Unstructured{backend, policy, route} {
		if err := applier.Apply(ctx, obj, tb); err != nil {
			fail("ApplyFailed", fmt.Sprintf("applying %s: %v", obj.GetKind(), err))
			return
		}
	}

	// A binding switched here from secret/external must not leave its old credential behind:
	// "zero Secrets" is this path's contract, not just "no new Secret".
	// Only a Secret this binding controls is removed; a same-named user Secret is left alone.
	stale := &corev1.Secret{}
	err = r.Get(ctx, client.ObjectKey{Namespace: tb.Namespace, Name: credentialSecretName(tb)}, stale)
	if err == nil && metav1.IsControlledBy(stale, tb) {
		err = r.Delete(ctx, stale)
	}
	if err != nil && !apierrors.IsNotFound(err) {
		fail("ApplyFailed", fmt.Sprintf("removing stale credential Secret: %v", err))
		return
	}

	endpoint := gateway.ToolEndpoint(r.GatewayName, r.GatewayNamespace, tb.Namespace, tb.Name)
	tb.Status.Endpoint = endpoint
	tb.Status.CredentialSecret = ""
	tb.Status.ChildResources = []platformv1beta1.ChildResourceStatus{
		{Kind: backend.GetKind(), Name: backend.GetName()},
		{Kind: policy.GetKind(), Name: policy.GetName()},
		{Kind: route.GetKind(), Name: route.GetName()},
	}

	if tb.Spec.ToolRef.Kind == toolRefKindRemoteMCPServer {
		patch, err := kagent.BuildRemoteMCPServerURLPatch(r.KagentAPI, tb.Namespace, tb.Spec.ToolRef.Name, endpoint)
		if err == nil {
			err = r.patchRemoteMCPServer(ctx, patch)
		}
		if err != nil {
			fail("ApplyFailed", fmt.Sprintf("pointing RemoteMCPServer %q at the gateway: %v", tb.Spec.ToolRef.Name, err))
			return
		}
		tb.Status.ChildResources = append(tb.Status.ChildResources,
			platformv1beta1.ChildResourceStatus{Kind: toolRefKindRemoteMCPServer, Name: tb.Spec.ToolRef.Name, Ready: true})
	}

	// Ready only once the gateway has both accepted the route AND attached the SPIFFE TLS
	// policy: a route live without its policy would dial the upstream without an SVID (which
	// the upstream rejects — fail-closed — but reporting it Ready would still be a lie).
	livePolicy := &unstructured.Unstructured{}
	livePolicy.SetGroupVersionKind(gateway.AgentgatewayPolicyGVK)
	liveRoute := &unstructured.Unstructured{}
	liveRoute.SetGroupVersionKind(gateway.HTTPRouteGVK)
	if err := r.Get(ctx, client.ObjectKeyFromObject(policy), livePolicy); err != nil {
		fail("ApplyFailed", fmt.Sprintf("reading back AgentgatewayPolicy: %v", err))
		return
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(route), liveRoute); err != nil {
		fail("ApplyFailed", fmt.Sprintf("reading back HTTPRoute: %v", err))
		return
	}
	policyOK, policyMsg := gateway.PolicyAttached(livePolicy)
	routeOK, routeMsg := gateway.RouteAccepted(liveRoute)
	tb.Status.ChildResources[1].Ready = policyOK
	tb.Status.ChildResources[2].Ready = routeOK
	tb.Status.ChildResources[0].Ready = policyOK && routeOK
	if !policyOK || !routeOK {
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady, metav1.ConditionUnknown,
			"GatewayPending", fmt.Sprintf("policy: %s; route: %s", orOK(policyOK, policyMsg), orOK(routeOK, routeMsg)))
		return
	}
	setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady, metav1.ConditionTrue, "SpiffeRouted", "")
}

func orOK(ok bool, msg string) string {
	if ok {
		return "ok"
	}
	return msg
}

// patchRemoteMCPServer applies a one-field patch to a RemoteMCPServer this operator does not
// own, under toolBindingFieldManager — see that constant's doc. No ownerRef and no managed
// label: the object belongs to whoever created it.
func (r *ToolBindingReconciler) patchRemoteMCPServer(ctx context.Context, patch *unstructured.Unstructured) error {
	return r.Patch(ctx, patch, client.Apply, //nolint:staticcheck // same rationale as Applier.Apply
		client.FieldOwner(toolBindingFieldManager), client.ForceOwnership)
}

// reconcileExternalCredential brokers tb's credential via an ExternalSecret when
// spec.credentialSource=external (M17). The operator creates the ExternalSecret and waits
// for ESO to materialize its target Secret — it never reads ESO's own CRs otherwise (no
// vendored CRDs, no envtest surface; the only contract point this codebase depends on is
// the materialized Secret's shape). The ExternalSecret's target IS
// credentialSecretName(tb) directly (no separate copy step the way the "secret" path
// needs): ESO already owns rotation of its own target Secret, so there is no user-owned
// source Secret to decouple the projected copy from.
func (r *ToolBindingReconciler) reconcileExternalCredential(ctx context.Context, tb *platformv1beta1.ToolBinding) {
	if tb.Spec.ExternalRef == nil || tb.Spec.ExternalRef.Key == "" {
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
			metav1.ConditionFalse, "ExternalRefMissing", "credentialSource=external requires spec.externalRef.key")
		return
	}

	storeRef := tb.Spec.ExternalRef.SecretStoreRef
	if storeRef == "" {
		storeRef = defaultSecretStoreRef
	}
	credName := credentialSecretName(tb)

	remoteRef := map[string]any{"key": tb.Spec.ExternalRef.Key}
	if tb.Spec.ExternalRef.Property != "" {
		remoteRef["property"] = tb.Spec.ExternalRef.Property
	}
	if tb.Spec.ExternalRef.Version != "" {
		remoteRef["version"] = tb.Spec.ExternalRef.Version
	}
	spec := map[string]any{
		"secretStoreRef": map[string]any{"name": storeRef, "kind": "SecretStore"},
		"target":         map[string]any{"name": credName},
		"data": []any{
			map[string]any{"secretKey": kagent.RemoteMCPServerCredentialKey, "remoteRef": remoteRef},
		},
	}
	if tb.Spec.ExternalRef.RefreshInterval != "" {
		spec["refreshInterval"] = tb.Spec.ExternalRef.RefreshInterval
	}
	externalSecret := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "external-secrets.io/v1",
		"kind":       "ExternalSecret",
		"metadata": map[string]any{
			"name":      credName,
			"namespace": tb.Namespace,
		},
		"spec": spec,
	}}
	if err := controllerutil.SetControllerReference(tb, externalSecret, r.Scheme); err != nil {
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
			metav1.ConditionFalse, "ApplyFailed", fmt.Sprintf("setting owner reference: %v", err))
		return
	}
	applier := NewApplier(r.Client, r.Scheme)
	if err := applier.Apply(ctx, externalSecret, tb); err != nil {
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
			metav1.ConditionFalse, "ApplyFailed", fmt.Sprintf("creating ExternalSecret: %v", err))
		return
	}

	// ESO materializing its target Secret is asynchronous (a real backend round-trip) — a
	// NotFound here means "still waiting on ESO," not a broken binding, so this reports
	// Unknown (never False) and relies on the periodic resync to notice once it lands,
	// matching the spiffe/external-deferred branches' own Unknown-not-False idiom above.
	materialized := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: tb.Namespace, Name: credName}, materialized); err != nil {
		if apierrors.IsNotFound(err) {
			setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
				metav1.ConditionUnknown, "ExternalSecretPending", "waiting for ESO to materialize the target Secret")
			return
		}
		setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
			metav1.ConditionFalse, "ApplyFailed", fmt.Sprintf("checking materialized Secret: %v", err))
		return
	}

	r.finishCredential(ctx, tb, credName, "ExternalSecretMaterialized")
}

// finishCredential is the tail both credential sources share once a Secret named credName
// (holding kagent.RemoteMCPServerCredentialKey) exists in tb's namespace: record it on
// status and, for toolRef.kind=RemoteMCPServer, patch the adopted RemoteMCPServer's
// spec.headersFrom to point at it. readyReason distinguishes how credName came to exist
// (SecretProjected vs ExternalSecretMaterialized) in the final Ready condition.
func (r *ToolBindingReconciler) finishCredential(ctx context.Context, tb *platformv1beta1.ToolBinding, credName, readyReason string) {
	tb.Status.CredentialSecret = credName
	tb.Status.Endpoint = ""
	tb.Status.ChildResources = []platformv1beta1.ChildResourceStatus{
		{Kind: "Secret", Name: credName, Ready: true},
	}

	if tb.Spec.ToolRef.Kind == toolRefKindRemoteMCPServer {
		headerName, err := r.ensureHeaderSecret(ctx, tb, credName)
		if err != nil {
			setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
				metav1.ConditionFalse, "ApplyFailed", fmt.Sprintf("deriving the Authorization header Secret: %v", err))
			return
		}
		tb.Status.ChildResources = append(tb.Status.ChildResources, platformv1beta1.ChildResourceStatus{Kind: "Secret", Name: headerName, Ready: true})
		patch, err := kagent.BuildRemoteMCPServerCredentialPatch(r.KagentAPI, tb.Namespace, tb.Spec.ToolRef.Name, headerName)
		if err != nil {
			setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
				metav1.ConditionFalse, "ApplyFailed", fmt.Sprintf("building RemoteMCPServer patch: %v", err))
			return
		}
		// Deliberately no ownerRef here: this operator co-owns only spec.headersFrom on an
		// object it does NOT create (see the type doc above) — SetControllerReference would
		// be wrong (and would fail outright once the RemoteMCPServer already has a
		// different controller owner, e.g. a future MCP-catalog controller).
		if err := r.patchRemoteMCPServer(ctx, patch); err != nil {
			setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady,
				metav1.ConditionFalse, "ApplyFailed", fmt.Sprintf("patching RemoteMCPServer %q: %v", tb.Spec.ToolRef.Name, err))
			return
		}
		tb.Status.ChildResources = append(tb.Status.ChildResources,
			platformv1beta1.ChildResourceStatus{Kind: toolRefKindRemoteMCPServer, Name: tb.Spec.ToolRef.Name, Ready: true})
	}

	setCondition(&tb.Status.Conditions, tb.Generation, conditionToolBindingCredentialReady, metav1.ConditionTrue, readyReason, "")
}

// ensureHeaderSecret derives, from credName's bare token, the Secret a RemoteMCPServer's
// headersFrom reads: kagent copies a Secret value into the header verbatim, and a tool expects
// "Authorization: Bearer <token>" (kagent.BearerHeaderSecretData). Derived on every pass rather
// than written into credName, because on the external path ESO owns credName and would replace
// any key it did not put there; re-deriving also carries a rotated token into the header.
func (r *ToolBindingReconciler) ensureHeaderSecret(ctx context.Context, tb *platformv1beta1.ToolBinding, credName string) (string, error) {
	source := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: tb.Namespace, Name: credName}, source); err != nil {
		return "", fmt.Errorf("reading credential Secret %s: %w", credName, err)
	}
	token, ok := source.Data[kagent.RemoteMCPServerCredentialKey]
	if !ok {
		return "", fmt.Errorf("credential Secret %s has no %q key", credName, kagent.RemoteMCPServerCredentialKey)
	}
	name := credName + "-header"
	header := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: tb.Namespace},
		Data:       kagent.BearerHeaderSecretData(token),
	}
	if err := controllerutil.SetControllerReference(tb, header, r.Scheme); err != nil {
		return "", fmt.Errorf("setting owner reference: %w", err)
	}
	if err := NewApplier(r.Client, r.Scheme).Apply(ctx, header, tb); err != nil {
		return "", err
	}
	return name, nil
}

func (r *ToolBindingReconciler) reconcileDelete(ctx context.Context, tb *platformv1beta1.ToolBinding) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(tb, platformv1beta1.Finalizer) {
		return ctrl.Result{}, nil
	}

	// The projected credential Secret is owner-ref garbage collected (SetControllerReference
	// above) — nothing to delete explicitly. The RemoteMCPServer headersFrom patch is left
	// in place deliberately: removing just our field-owned slice entry on delete would
	// require a read-modify-write against an object we don't fully own, and a stale header
	// pointing at a Secret that's about to be GC'd fails safely (the MCP call errors on next
	// use, which is the correct fail-closed behavior — better than racing a field-scoped
	// SSA removal against the owner Secret's GC).
	controllerutil.RemoveFinalizer(tb, platformv1beta1.Finalizer)
	if err := r.Update(ctx, tb); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// credentialSecretName is the deterministic name of the projected credential Secret for tb.
func credentialSecretName(tb *platformv1beta1.ToolBinding) string {
	return credentialSecretPrefix + tb.Name + credentialSecretSuffix
}

// SetupWithManager sets up the controller with the Manager.
func (r *ToolBindingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.ToolBinding{}).
		Named("toolbinding").
		Complete(r)
}
