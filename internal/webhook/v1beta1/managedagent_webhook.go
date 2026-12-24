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

package v1beta1

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller"
	"github.com/intutic/agent-idp/pkg/fleet"
	"github.com/intutic/agent-idp/pkg/guardrails"
	"github.com/intutic/agent-idp/pkg/harness"
	"github.com/intutic/agent-idp/pkg/providerrouter"
	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/sandboxclass"
)

// nolint:unused
// log is for logging in this package.
var managedagentlog = logf.Log.WithName("managedagent-resource")

// defaultGuardrailPolicyName is applied by the defaulter when spec.guardrails.policyRef is
// unset.
const defaultGuardrailPolicyName = "default-guardrails"

// sandboxRuntimeRunc matches ManagedAgent.spec.sandbox.runtime's "runc" enum value —
// the one runtime this webhook rejects for tenants requiring stronger isolation.
const sandboxRuntimeRunc = "runc"

// This webhook reads Tenant, ModelRoute, ProviderPolicy, and GuardrailPolicy for the
// cross-resource checks below, and Workspace for tenant inference. Tenant/ProviderPolicy
// RBAC already comes from their own controllers; ModelRoute/Workspace/GuardrailPolicy have
// no controller (resource-only kinds), so their read RBAC is granted here. The ClusterClaim
// read is the cluster-isolation rule asking whether THIS cluster is a tenant's reserved spoke.
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelroutes,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=workspaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=guardrailpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=toolbindings,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=clusterclaims,verbs=get;list;watch

// SetupManagedAgentWebhookWithManager registers the webhook for ManagedAgent in the manager.
func SetupManagedAgentWebhookWithManager(mgr ctrl.Manager) error {
	return SetupManagedAgentWebhookWithManagerFor(mgr, ManagedAgentWebhookOptions{})
}

// ManagedAgentWebhookOptions is what the ManagedAgent webhooks need to know about the operator
// they run in.
type ManagedAgentWebhookOptions struct {
	// GatewayEnabled says the operator fronts agents with agentgateway (AGENTGATEWAY_NAME set):
	// an External agent is admitted only then, since the gateway is its only path and guard.
	GatewayEnabled bool
}

// SetupManagedAgentWebhookWithManagerFor registers the webhooks for an operator configured as o.
func SetupManagedAgentWebhookWithManagerFor(mgr ctrl.Manager, o ManagedAgentWebhookOptions) error {
	return ctrl.NewWebhookManagedBy(mgr, &platformv1beta1.ManagedAgent{}).
		WithValidator(&ManagedAgentCustomValidator{Client: mgr.GetAPIReader(), Cache: mgr.GetClient(), GatewayEnabled: o.GatewayEnabled}).
		WithDefaulter(&ManagedAgentCustomDefaulter{Client: mgr.GetAPIReader()}).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-platform-agentidp-io-v1beta1-managedagent,mutating=true,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=managedagents,verbs=create;update,versions=v1beta1,name=mmanagedagent-v1beta1.kb.io,admissionReviewVersions=v1

// ManagedAgentCustomDefaulter sets defaults that CRD-level structural defaulting cannot
// express because they depend on other cluster state (a Workspace binding) or on a
// platform-wide default this package owns rather than the CRD schema (the warm pool name).
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as it is used only for temporary operations and does not need to be deeply copied.
type ManagedAgentCustomDefaulter struct {
	// Client is an UNCACHED reader (manager.GetAPIReader), deliberately. Admission decides
	// whether a reference resolves, and the manager's cached client can lag the API server by
	// enough to answer "not found" for an object that was created moments earlier — so
	// `kubectl apply -f policy.yaml && kubectl apply -f route.yaml` could be rejected for a
	// policy that plainly exists. Caught by CI on a loaded runner (2026-09-22); invisible
	// locally, where the cache syncs faster than the next request arrives. Validators only Get
	// and List, so the extra API round trip per admission is the whole cost.
	Client client.Reader
}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the Kind ManagedAgent.
func (d *ManagedAgentCustomDefaulter) Default(ctx context.Context, obj *platformv1beta1.ManagedAgent) error {
	managedagentlog.Info("Defaulting for ManagedAgent", "name", obj.GetName())

	if obj.Spec.Guardrails.PolicyRef == "" {
		obj.Spec.Guardrails.PolicyRef = defaultGuardrailPolicyName
	}

	classUnresolved := false
	if obj.Spec.Sandbox.Enabled == nil && obj.Spec.Sandbox.ClassName != "" {
		// A SandboxClass decides where the harness runs: agent-sandbox, or Substrate through
		// kagent. A class that cannot be read here leaves the field unset: validation names the
		// problem, and a placed agent's class lives on its member clusters, where guessing wrong
		// would fix the agent on the wrong side for its lifetime (className is immutable).
		class, problem, err := sandboxclass.Get(ctx, d.Client, obj)
		if err == nil && problem == nil {
			obj.Spec.Sandbox.Enabled = ptr.To(class.Spec.Provider == platformv1beta1.SandboxProviderAgentSandbox &&
				obj.Spec.Harness.Type != platformv1beta1.HarnessTypeDeclarative)
		} else {
			classUnresolved = true
		}
	}
	if !classUnresolved && obj.Spec.Harness.Type != platformv1beta1.HarnessTypeDeclarative &&
		obj.Spec.Harness.Type != platformv1beta1.HarnessTypeExternal && obj.Spec.Sandbox.Enabled == nil {
		// Custom and catalog harnesses run in agent-sandbox by default
		// (docs/spec/agent-runtime-contract.md §4). Only an unset field is defaulted: an explicit
		// false is the author's choice of a kagent byo Harness, which validateKagentBYO checks.
		obj.Spec.Sandbox.Enabled = ptr.To(true)
	}
	// sandbox.warmPool is never defaulted (Slice A2, 2026-09-24): a shared pool's template is
	// fixed, so an agent on it gets no guardian, no TOOL_* env and no model wiring of its own
	// — only an author who wants exactly that asks for it, and validation refuses it when the
	// spec also asks for guardrails, tools or per-session sandboxes. An empty warmPool means
	// the per-agent pool the sandbox facet builds from the harness image.

	// Stamp the guardian label: the chart's NetworkPolicies admit guardian-bearing pods by it
	// (approvals, memory-mcp, usage-ingest, test doubles) and the guardian renderers copy it
	// onto the pods they build. Stamped here (not only as a structural default) so it also
	// lands on objects that predate the guardrails feature and get updated later.
	if obj.Labels == nil {
		obj.Labels = map[string]string{}
	}
	if _, set := obj.Labels[platformv1beta1.LabelInjectGuardian]; !set {
		obj.Labels[platformv1beta1.LabelInjectGuardian] = "true"
	}

	if obj.Spec.TenantRef == "" {
		if tenantRef, ok := d.inferTenantFromWorkspace(ctx, obj.GetNamespace()); ok {
			obj.Spec.TenantRef = tenantRef
		}
	}

	return nil
}

// inferTenantFromWorkspace looks up the Workspace bound to namespace (a Workspace's own
// metadata.namespace is the namespace it binds — see WorkspaceSpec's doc) and returns its
// tenantRef. Returns ok=false (leaving TenantRef unset, not erroring the request) when no
// Workspace is bound or more than one is found — an ambiguous/missing binding is not this
// webhook's problem to solve; Kyverno (M11) enforces at most one Workspace per namespace.
func (d *ManagedAgentCustomDefaulter) inferTenantFromWorkspace(ctx context.Context, namespace string) (string, bool) {
	var workspaces platformv1beta1.WorkspaceList
	if err := d.Client.List(ctx, &workspaces, client.InNamespace(namespace)); err != nil {
		managedagentlog.Error(err, "listing workspaces for tenant inference", "namespace", namespace)
		return "", false
	}
	if len(workspaces.Items) != 1 {
		return "", false
	}
	return workspaces.Items[0].Spec.TenantRef, true
}

// TODO(user): change verbs to "verbs=create;update;delete" if you want to enable deletion validation.
// NOTE: If you want to customise the 'path', use the flags '--defaulting-path' or '--validation-path'.
// +kubebuilder:webhook:path=/validate-platform-agentidp-io-v1beta1-managedagent,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=managedagents,verbs=create;update,versions=v1beta1,name=vmanagedagent-v1beta1.kb.io,admissionReviewVersions=v1

// ManagedAgentCustomValidator enforces cross-resource rules CEL cannot express (CEL rules
// on the CRD schema only see `self` — the object being validated — never other cluster
// objects). The harness.type=Custom-needs-image, model.backend=ExternalAPI-needs-provider,
// and VLLM/SGLang-needs-hardware rules are deliberately NOT duplicated here: they are CEL
// rules on the schema (managedagent_types.go), enforced structurally before any webhook
// runs, so a duplicate check here could never fire.
//
// Every check below is fail-closed: a lookup error (including NotFound on a referenced
// object) denies the request rather than silently skipping the check, matching
// ProviderPolicy's ADR-010 fail-closed admission requirement. The exception is the
// GuardrailPolicy provider-availability check, which is a warning per the design doc's
// admission pseudocode (`warn(...)`, not a deny) — an unavailable guardrail provider is a
// platform installation gap, not proof this specific agent is unsafe to admit.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type ManagedAgentCustomValidator struct {
	// Client is an UNCACHED reader (manager.GetAPIReader), deliberately. Admission decides
	// whether a reference resolves, and the manager's cached client can lag the API server by
	// enough to answer "not found" for an object that was created moments earlier — so
	// `kubectl apply -f policy.yaml && kubectl apply -f route.yaml` could be rejected for a
	// policy that plainly exists. Caught by CI on a loaded runner (2026-09-22); invisible
	// locally, where the cache syncs faster than the next request arrives. Validators only Get
	// and List, so the extra API round trip per admission is the whole cost.
	Client client.Reader
	// Cache is the manager's CACHED client, used for one thing: counting a tenant's ManagedAgents
	// against Tenant.spec.quotas.maxAgents through the spec.tenantRef field index. That count
	// must not go to the API server on every admission (it is cluster-wide), and a cache that lags
	// by one object only ever admits one agent too many for one reconcile — the Workspace
	// reconciler's ResourceQuota (count/managedagents…) is the hard stop per namespace.
	Cache client.Reader
	// GatewayEnabled: see ManagedAgentWebhookOptions.GatewayEnabled.
	GatewayEnabled bool
}

// indexManagedAgentByTenant mirrors controller.IndexManagedAgentByTenant (internal/controller/
// indexers.go) — the webhook package cannot import the controller package.
const indexManagedAgentByTenant = "spec.tenantRef"

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type ManagedAgent.
func (v *ManagedAgentCustomValidator) ValidateCreate(ctx context.Context, obj *platformv1beta1.ManagedAgent) (admission.Warnings, error) {
	managedagentlog.Info("Validation for ManagedAgent upon creation", "name", obj.GetName())
	return v.validate(ctx, obj)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type ManagedAgent.
func (v *ManagedAgentCustomValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *platformv1beta1.ManagedAgent) (admission.Warnings, error) {
	managedagentlog.Info("Validation for ManagedAgent upon update", "name", newObj.GetName())
	if oldObj != nil && oldObj.Spec.Sandbox.ClassName != "" && oldObj.Spec.Sandbox.ClassName != newObj.Spec.Sandbox.ClassName {
		ctx = context.WithValue(ctx, classChangedKey{}, oldObj.Spec.Sandbox.ClassName)
	}
	return v.validate(ctx, newObj)
}

// classChangedKey carries, through an update's validation, the SandboxClass an agent is moving
// away from.
type classChangedKey struct{}

// classChangedFrom answers the class an update moves the agent away from ("" when it keeps it).
func classChangedFrom(ctx context.Context) string {
	from, _ := ctx.Value(classChangedKey{}).(string)
	return from
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type ManagedAgent.
func (v *ManagedAgentCustomValidator) ValidateDelete(_ context.Context, obj *platformv1beta1.ManagedAgent) (admission.Warnings, error) {
	managedagentlog.Info("Validation for ManagedAgent upon deletion", "name", obj.GetName())
	return nil, nil
}

func (v *ManagedAgentCustomValidator) validate(ctx context.Context, ma *platformv1beta1.ManagedAgent) (admission.Warnings, error) {
	// Every cross-resource check below is fail-closed against LIVE cluster state — which
	// means an object mid-deletion can get permanently stuck if any referenced dependency
	// (Tenant, ModelRoute, ToolBinding, ...) is torn down first: finalizer removal is
	// itself an Update, so it re-runs this same validator, and a denial there means the
	// finalizer can never clear. Found live (kind, Aug 2026): a namespace delete tore down
	// a ManagedAgent's ToolBinding before its own finalizer-removal update landed, denying
	// that update forever with "ToolBinding ... not found" — the object sat in
	// Terminating for 9+ hours, retried every few minutes, never able to succeed. Exempting
	// objects with a non-nil DeletionTimestamp is the standard fix: at that point we're
	// only trying to let finalizers clear, not admit a new desired state.
	if !ma.GetDeletionTimestamp().IsZero() {
		return nil, nil
	}

	var warnings admission.Warnings

	if err := v.validateHarness(ma); err != nil {
		return nil, err
	}
	if err := validateSandboxName(ma); err != nil {
		return nil, err
	}
	if err := validateVendorModel(ma); err != nil {
		return nil, err
	}
	warnings = append(warnings, v.externalWarnings(ma)...)
	warnings = append(warnings, v.replicasWarnings(ma)...)
	warnings = append(warnings, v.hardwareWarnings(ctx, ma)...)
	classWarnings, err := v.validateHarnessClass(ctx, ma)
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, classWarnings...)
	if err := v.validateKagentBYO(ctx, ma); err != nil {
		return nil, err
	}

	// A shared warm pool runs a fixed template: no guardian, no TOOL_* env, no per-session
	// wiring. Anything in the spec that needs per-agent wiring is therefore refused with a
	// shared pool rather than admitted unguarded (Slice A2; before, sessions only warned).
	if ma.Spec.Sandbox.IsEnabled() && ma.Spec.Sandbox.WarmPool != "" {
		if reason := sharedPoolConflict(ma); reason != "" {
			return nil, denyf("sandbox.warmPool %q is a shared pool with a fixed template and cannot carry %s; leave warmPool empty for the per-agent pool",
				ma.Spec.Sandbox.WarmPool, reason)
		}
		if err := v.validateSharedPoolImage(ctx, ma); err != nil {
			return nil, err
		}
		warnings = append(warnings, fmt.Sprintf("sandbox.warmPool %q: the pool's fixed template runs; spec.model is not delivered to it", ma.Spec.Sandbox.WarmPool))
	}

	var tenant *platformv1beta1.Tenant
	if ma.Spec.TenantRef != "" {
		tenant = &platformv1beta1.Tenant{}
		if err := v.Client.Get(ctx, client.ObjectKey{Name: ma.Spec.TenantRef}, tenant); err != nil {
			return nil, denyf("resolving tenantRef %q: %v", ma.Spec.TenantRef, err)
		}
		if err := v.checkTenantQuota(ctx, tenant, ma); err != nil {
			return nil, err
		}
		if ma.Spec.Sandbox.IsEnabled() && ma.Spec.Sandbox.Runtime == sandboxRuntimeRunc && requiresIsolation(tenant) {
			return nil, denyf("sandbox.runtime=runc is not permitted for tenant %q (isolationMode=%q requires gvisor/kata/firecracker)",
				ma.Spec.TenantRef, tenant.Spec.IsolationMode)
		}
	}

	// Provider policy and data residency (M23): the same providerrouter.CheckAgent the model
	// facet re-runs at reconcile time, so admission and runtime cannot disagree.
	decision, err := providerrouter.CheckAgent(ctx, v.Client, ma, "")
	if err != nil {
		return nil, denyf("checking model provider policy: %v", err)
	}
	if !decision.Allowed {
		return nil, denyf("%s", decision.Reason)
	}
	if ma.Spec.Placement != nil {
		if err := v.validatePlacement(ctx, ma); err != nil {
			return nil, err
		}
		warnings = append(warnings, placementWarnings(ma.Spec.Placement)...)
		if w := controller.PlacementPreview(ctx, v.Client, ma); w != "" {
			warnings = append(warnings, w)
		}
	}
	isolationWarnings, err := v.validateIsolation(ctx, ma, tenant)
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, isolationWarnings...)

	if ma.Spec.Guardrails.PolicyRef != "" {
		w := v.checkGuardrailAvailability(ctx, ma.GetNamespace(), ma.Spec.Guardrails.PolicyRef)
		warnings = append(warnings, w...)
	}

	if ma.Spec.Harness.Type == platformv1beta1.HarnessTypeDeclarative {
		for _, t := range ma.Spec.Tools {
			if t.Kind == platformv1beta1.ToolKindUTCP {
				return nil, denyf("tools[%q]: kind UTCP needs a harness that reads the manual itself; kagent's Declarative harness speaks MCP only", t.Name)
			}
		}
	}
	if ref := ma.Spec.PipelineBindingRef; ref != "" {
		if err := v.Client.Get(ctx, client.ObjectKey{Namespace: ma.GetNamespace(), Name: ref}, &platformv1beta1.PipelineBinding{}); err != nil {
			return nil, denyf("resolving pipelineBindingRef %q: %v", ref, err)
		}
	}
	if err := v.validateToolBindingRefs(ctx, ma); err != nil {
		return nil, err
	}

	return warnings, nil
}

// validateToolBindingRefs denies a dangling spec.tools[].toolBindingRef (M13) — a
// ManagedAgent referencing a ToolBinding that doesn't exist would silently never get that
// tool wired in (resolveAgentTools omits unresolvable bindings rather than erroring the
// whole reconcile), which is the right degrade-gracefully behavior for a binding that
// simply hasn't converged yet, but the WRONG behavior for a plain typo at admission time —
// this check catches the typo case fail-closed, matching every other cross-resource check
// in this validator.
func (v *ManagedAgentCustomValidator) validateToolBindingRefs(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	for _, t := range ma.Spec.Tools {
		if t.ToolBindingRef == "" {
			continue
		}
		tb := &platformv1beta1.ToolBinding{}
		if err := v.Client.Get(ctx, client.ObjectKey{Namespace: ma.GetNamespace(), Name: t.ToolBindingRef}, tb); err != nil {
			return denyf("resolving tools[%q].toolBindingRef %q: %v", t.Name, t.ToolBindingRef, err)
		}
	}
	return nil
}

// checkTenantQuota validates the Tenant's quota values and enforces maxAgents: a ManagedAgent
// is denied when the tenant already has maxAgents OTHER agents (an update to an existing agent
// never trips it). The count comes from the cached spec.tenantRef index (see Cache's doc for the
// lag it accepts); tenants with maxAgents 0 are unlimited, matching the Tenant CRD's doc.
func (v *ManagedAgentCustomValidator) checkTenantQuota(ctx context.Context, tenant *platformv1beta1.Tenant, ma *platformv1beta1.ManagedAgent) error {
	if tenant.Spec.Quotas.MaxAgents < 0 || tenant.Spec.Quotas.MaxGPUs < 0 {
		return denyf("tenant %q has a negative quota configured", tenant.GetName())
	}
	if tenant.Spec.Quotas.MaxAgents == 0 || v.Cache == nil {
		return nil
	}
	var list platformv1beta1.ManagedAgentList
	if err := v.Cache.List(ctx, &list, client.MatchingFields{indexManagedAgentByTenant: tenant.Name}); err != nil {
		return denyf("counting tenant %q's agents: %v", tenant.Name, err)
	}
	others := 0
	for i := range list.Items {
		if list.Items[i].Namespace == ma.Namespace && list.Items[i].Name == ma.Name {
			continue
		}
		others++
	}
	if int32(others) >= tenant.Spec.Quotas.MaxAgents { //nolint:gosec // bounded by the tenant's object count
		return denyf("tenant %q already has %d ManagedAgents, its quotas.maxAgents", tenant.Name, others)
	}
	return nil
}

// requiresIsolation reports whether tenant's isolation mode demands hard sandbox isolation
// (gVisor/Kata/Firecracker) rather than permitting the bare runc RuntimeClass.
// validateIsolation is where the agent runs and what it shares: its tenant's cluster isolation,
// and the SandboxClass it names.
func (v *ManagedAgentCustomValidator) validateIsolation(ctx context.Context, ma *platformv1beta1.ManagedAgent,
	tenant *platformv1beta1.Tenant) (admission.Warnings, error) {
	if err := v.validateClusterIsolation(ctx, ma, tenant); err != nil {
		return nil, err
	}
	return v.validateSandboxClass(ctx, ma, tenant)
}

// validateSandboxClass checks the SandboxClass ma names, through the same pkg/sandboxclass the
// facets resolve it with: it must exist, fit the agent's harness path, and keep off the host
// kernel for a tenant that requires isolation. Readiness is per cluster and is written after the
// class exists, so a class that is not Ready (yet) only warns; the agent's conditions carry it.
// A class missing here only warns for a placed agent, which runs on member clusters, and on an
// update that keeps the class: refusing would lock an agent whose class was deleted out of every
// edit, its own deletion's finalizer updates aside. An update that moves the agent to another
// class must name one that exists, and is warned what moving costs.
func (v *ManagedAgentCustomValidator) validateSandboxClass(ctx context.Context, ma *platformv1beta1.ManagedAgent,
	tenant *platformv1beta1.Tenant) (admission.Warnings, error) {
	class, problem, err := sandboxclass.Get(ctx, v.Client, ma)
	switch {
	case err != nil:
		return nil, denyf("resolving sandbox.className: %v", err)
	case problem != nil && ma.Spec.Placement != nil:
		return admission.Warnings{problem.Message + "; it must exist on the clusters the agent is placed on"}, nil
	case problem != nil && isUpdate(ctx) && classChangedFrom(ctx) == "":
		return admission.Warnings{problem.Message + "; the agent waits until it does"}, nil
	case problem != nil:
		return nil, denyf("%s", problem.Message)
	case class == nil:
		return nil, nil
	}
	if p := sandboxclass.Fits(class, ma); p != nil {
		return nil, denyf("%s", p.Message)
	}
	if tenant != nil {
		if p := sandboxclass.PermitsTenant(class, tenant); p != nil {
			return nil, denyf("%s", p.Message)
		}
	}
	var warnings admission.Warnings
	if from := classChangedFrom(ctx); from != "" {
		if class.Spec.Provider == platformv1beta1.SandboxProviderSubstrate {
			warnings = append(warnings, fmt.Sprintf("moving from SandboxClass %s to %s: new conversations start in %s's pool; "+
				"conversations already running stay in %s's pool, which is kept until they end", from, class.Name, class.Name, from))
		} else {
			warnings = append(warnings, fmt.Sprintf("moving from SandboxClass %s to %s recreates the agent's sandboxes; "+
				"a hibernated (Suspend) workspace is not carried over", from, class.Name))
		}
	}
	if p := sandboxclass.Ready(class); p != nil && ma.Spec.Placement == nil {
		return append(warnings, p.Message+"; the agent waits until it is"), nil
	}
	return warnings, nil
}

// isUpdate reports whether the admission request in ctx is an update; a direct call has none.
func isUpdate(ctx context.Context) bool {
	req, err := admission.RequestFromContext(ctx)
	return err == nil && req.Operation == admissionv1.Update
}

// requiresIsolation reports whether tenant needs more than namespace isolation.
func requiresIsolation(tenant *platformv1beta1.Tenant) bool {
	return tenant.Spec.IsolationMode != "" && tenant.Spec.IsolationMode != platformv1beta1.IsolationModeNamespace
}

// validateClusterIsolation is the admission half of Tenant.spec.isolationMode=cluster:
//
//  1. An agent of a cluster-isolated tenant must be placed — unless this very cluster claims to
//     be one of the tenant's reserved spokes, in which case the agent runs here without placement
//     (that is what the hub's propagated copy looks like on a spoke running the full chart).
//  2. Nobody may select by the platform-owned tenant.agentidp.io claim.
//  3. For the deprecated clusterSet form: a tenant that still names its reserved ClusterSet keeps
//     its agents in it, and other tenants' agents out of it.
//
// The hub's scheduler enforces exclusivity regardless, from the FleetClusters' spec.tenant; this
// catches the contradiction where the author can see it.
func (v *ManagedAgentCustomValidator) validateClusterIsolation(ctx context.Context, ma *platformv1beta1.ManagedAgent, tenant *platformv1beta1.Tenant) error {
	isolated := tenant != nil && tenant.Spec.IsolationMode == platformv1beta1.IsolationModeCluster
	reservedSet := ""
	if isolated && tenant.Spec.Placement != nil {
		reservedSet = tenant.Spec.Placement.ClusterSet
	}

	if ma.Spec.Placement == nil {
		if !isolated {
			return nil
		}
		local, err := fleet.LocalTenantClaim(ctx, v.Client)
		if err != nil {
			return denyf("checking whether this cluster is reserved for tenant %q: %v", tenant.Name, err)
		}
		if local == tenant.Name {
			return nil
		}
		return denyf("tenant %q has isolationMode=cluster: its agents run only on the FleetClusters reserved for it — set spec.placement", tenant.Name)
	}

	for _, claim := range ma.Spec.Placement.RequiredClaims {
		if claim.Name == fleet.TenantClaim {
			return denyf("placement claim %s is platform-owned: it is set from the tenant's isolationMode, not by hand", fleet.TenantClaim)
		}
	}
	set := ma.Spec.Placement.ClusterSet
	if set == "" {
		return nil
	}
	if isolated {
		if reservedSet != "" && set != reservedSet {
			return denyf("tenant %q is isolated to ClusterSet %q; placement.clusterSet %q is not it", tenant.Name, reservedSet, set)
		}
		return nil
	}
	tenants := &platformv1beta1.TenantList{}
	if err := v.Client.List(ctx, tenants); err != nil {
		return denyf("listing Tenants to check ClusterSet reservations: %v", err)
	}
	for i := range tenants.Items {
		t := &tenants.Items[i]
		if t.Spec.IsolationMode == platformv1beta1.IsolationModeCluster && t.Spec.Placement != nil && t.Spec.Placement.ClusterSet == set {
			return denyf("ClusterSet %q is reserved for tenant %q; only that tenant's agents may be placed there", set, t.Name)
		}
	}
	return nil
}

// validatePlacement denies a fleet placement that residency makes unsatisfiable: a
// tenant/provider residency conflict, or a selector (or deprecated jurisdiction claim) the user
// wrote that allows a jurisdiction the residency forbids or the provider policy denies. The
// hub's scheduler enforces both regardless; this catches the contradiction where the user can
// see it.
func (v *ManagedAgentCustomValidator) validatePlacement(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	p := ma.Spec.Placement
	if p.ClusterSelector != nil {
		if _, err := metav1.LabelSelectorAsSelector(p.ClusterSelector); err != nil {
			return denyf("placement.clusterSelector: %v", err)
		}
	}
	jurisdiction, err := providerrouter.AgentPlacementJurisdiction(ctx, v.Client, ma)
	if err != nil {
		return denyf("resolving placement jurisdiction: %v", err)
	}
	denied, err := providerrouter.AgentDeniedJurisdictions(ctx, v.Client, ma)
	if err != nil {
		return denyf("resolving denied jurisdictions: %v", err)
	}
	isDenied := func(j string) bool {
		return slices.ContainsFunc(denied, func(d string) bool { return strings.EqualFold(d, j) })
	}
	if jurisdiction != "" && isDenied(jurisdiction) {
		return denyf("residency confines this agent to jurisdiction %s, which its provider policy denies", jurisdiction)
	}
	if jurisdiction == "" && len(denied) == 0 {
		return nil
	}
	// contradicts denies a placement requiring a jurisdiction residency forbids or the provider
	// policy denies.
	contradicts := func(source string, values []string) error {
		for _, value := range values {
			if jurisdiction != "" && !strings.EqualFold(value, jurisdiction) {
				return denyf("placement requires %s=%s, but residency confines this agent to jurisdiction %s", source, value, jurisdiction)
			}
			if isDenied(value) {
				return denyf("placement requires %s=%s, which the agent's provider policy denies", source, value)
			}
		}
		return nil
	}
	for _, claim := range p.RequiredClaims {
		if claim.Name == fleet.JurisdictionClaim {
			if err := contradicts(fleet.JurisdictionClaim, claim.Values); err != nil {
				return err
			}
		}
	}
	if sel := p.ClusterSelector; sel != nil {
		if value, ok := sel.MatchLabels[platformv1beta1.FleetLabelJurisdiction]; ok {
			if err := contradicts(platformv1beta1.FleetLabelJurisdiction, []string{value}); err != nil {
				return err
			}
		}
		for _, expr := range sel.MatchExpressions {
			if expr.Key == platformv1beta1.FleetLabelJurisdiction && expr.Operator == metav1.LabelSelectorOpIn {
				if err := contradicts(platformv1beta1.FleetLabelJurisdiction, expr.Values); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// placementWarnings names the deprecated placement fields in use and their replacement.
func placementWarnings(p *platformv1beta1.PlacementSpec) admission.Warnings {
	var w admission.Warnings
	if p.ClusterSet != "" {
		w = append(w, fmt.Sprintf("placement.clusterSet is deprecated: use placement.clusterSelector.matchLabels %s: %s",
			platformv1beta1.FleetLabelClusterSet, p.ClusterSet))
	}
	if len(p.RequiredClaims) > 0 {
		w = append(w, "placement.requiredClaims is deprecated and no longer reads the cluster's own ClusterClaims: "+
			"use placement.clusterSelector over FleetCluster labels ("+platformv1beta1.FleetLabelJurisdiction+", "+platformv1beta1.FleetLabelRegion+", or spec.labels)")
	}
	return w
}

// checkGuardrailAvailability warns (never denies) when the resolved GuardrailPolicy names
// a provider that is not registered in this operator build.
func (v *ManagedAgentCustomValidator) checkGuardrailAvailability(ctx context.Context, namespace, policyRef string) admission.Warnings {
	gp := &platformv1beta1.GuardrailPolicy{}
	if err := v.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: policyRef}, gp); err != nil {
		if apierrors.IsNotFound(err) {
			return admission.Warnings{fmt.Sprintf("guardrailPolicy %q not found", policyRef)}
		}
		return admission.Warnings{fmt.Sprintf("could not resolve guardrailPolicy %q: %v", policyRef, err)}
	}
	if _, ok := guardrails.Get(gp.Spec.Provider); !ok {
		return admission.Warnings{fmt.Sprintf("guardrail provider %q is not installed on this cluster", gp.Spec.Provider)}
	}
	return nil
}

// sharedPoolConflict names what in ma's spec a shared warm pool cannot provide, or "" when
// nothing does: guardrails (the guardian is injected into the per-agent template only), tool
// bindings (TOOL_* env is rendered into that template too) and per-session sandboxes (each
// session would run the bare pool template).
func sharedPoolConflict(ma *platformv1beta1.ManagedAgent) string {
	var conflicts []string
	g := ma.Spec.Guardrails
	if (g.DLP != "" && g.DLP != "none") || (g.PromptInjection != "" && g.PromptInjection != "none") {
		conflicts = append(conflicts, "guardrails (no guardian in a shared template)")
	}
	if len(ma.Spec.Tools) > 0 {
		conflicts = append(conflicts, "tools (no TOOL_* env in a shared template)")
	}
	if ma.Spec.Sandbox.Workspace != nil {
		conflicts = append(conflicts, "sandbox.workspace (a shared template mounts no volume)")
	}
	if r := ma.Spec.Sandbox.Resources; len(r.Requests)+len(r.Limits) > 0 {
		conflicts = append(conflicts, "sandbox.resources (a shared template's size is fixed)")
	}
	if ma.Spec.Sandbox.SessionScoped() {
		conflicts = append(conflicts, "sandbox.scope=session (every session would run the bare pool template)")
	}
	h := ma.Spec.Harness
	if h.SystemMessage != "" {
		conflicts = append(conflicts, "harness.systemMessage (a shared template sets no AGENTIDP_SYSTEM_MESSAGE)")
	}
	if len(h.Command) > 0 || len(h.Args) > 0 || len(h.Env) > 0 {
		conflicts = append(conflicts, "harness.command, args or env (a shared template's container is fixed)")
	}
	return strings.Join(conflicts, ", ")
}

// validateHarness refuses harness fields that would otherwise be dropped without a word: an
// image on a type that runs someone else's, and container settings or a sandbox on a Declarative
// harness (kagent runs it, from kagent's image). Environment names the platform sets itself are
// refused by the CRD's own schema.
func (v *ManagedAgentCustomValidator) validateHarness(ma *platformv1beta1.ManagedAgent) error {
	h := ma.Spec.Harness
	switch h.Type {
	case platformv1beta1.HarnessTypeDeclarative:
		if h.Image != "" || len(h.Command) > 0 || len(h.Args) > 0 || len(h.Env) > 0 {
			return denyf("harness.image, command, args and env do not apply to a Declarative harness, which runs kagent's own image; use type Custom to run your own")
		}
		if ma.Spec.Sandbox.IsEnabled() {
			return denyf("sandbox.enabled: a Declarative harness runs in kagent, not in agent-sandbox; use type Custom or a HarnessClass to run a sandboxed harness")
		}
	case platformv1beta1.HarnessTypeCustom:
	case platformv1beta1.HarnessTypeExternal:
		// The CRD's rules hold the shape (external set, nothing to run, no sandbox, tools or
		// placement); what they cannot see is whether this operator has a gateway.
		if !v.GatewayEnabled {
			return denyf("harness.type External: an External agent is reached only through the gateway, and this installation runs without one (agentgateway.enabled)")
		}
		// With no A2A endpoint, the agent is a client of the platform's models: one without a
		// model would be nothing at all.
		if (h.External == nil || h.External.URL == "") && ma.Spec.Model.Backend == "" {
			return denyf("harness.external: an External agent with no url is a client of the platform's models only, and needs spec.model")
		}
	default:
		if h.Image != "" {
			return denyf("harness.image does not apply to type %s, whose HarnessClass supplies the image; use type Custom to run your own image", h.Type)
		}
	}
	return nil
}

// sandboxNameLimit is the longest Sandbox name agent-sandbox accepts with a Service (a DNS label;
// v1.0.6 refuses longer at admission). A sandboxed agent's Sandbox is named <agent>-sandbox
// (pkg/sandbox.ClaimName); a per-session one <agent>-session-<12 hex>-sandbox (the session broker's
// sessionName, then pkg/sandbox.SessionClaimName).
const (
	sandboxNameLimit     = 63
	sandboxSuffix        = len("-sandbox")
	sessionSandboxSuffix = len("-session-") + 12 + len("-sandbox")
)

// validateSandboxName refuses a sandboxed agent whose name leaves its Sandbox's name too long.
func validateSandboxName(ma *platformv1beta1.ManagedAgent) error {
	if !ma.Spec.Sandbox.IsEnabled() {
		return nil
	}
	suffix, kind := sandboxSuffix, "sandbox"
	if ma.Spec.Sandbox.SessionScoped() {
		suffix, kind = sessionSandboxSuffix, "per-session sandbox"
	}
	if max := sandboxNameLimit - suffix; len(ma.Name) > max {
		return denyf("metadata.name: a %s agent's name may be at most %d characters (its Sandbox's name is the name plus %d, and must fit in %d); %q is %d",
			kind, max, suffix, sandboxNameLimit, ma.Name, len(ma.Name))
	}
	return nil
}

// replicasWarnings says when spec.replicas (and an autoscaler driving it through the scale
// subresource) changes nothing, which is always: no runtime runs an agent as replicas.
func (v *ManagedAgentCustomValidator) replicasWarnings(ma *platformv1beta1.ManagedAgent) admission.Warnings {
	r := ma.Spec.Replicas
	if r == nil || *r == 1 {
		return nil
	}
	var why string
	switch {
	case ma.Spec.Harness.Type == platformv1beta1.HarnessTypeExternal:
		why = "an External agent runs off the platform"
	case ma.Spec.Sandbox.IsEnabled():
		why = "a sandboxed agent runs one sandbox per agent, or one per session with sandbox.scope session"
	default:
		why = "kagent runs one instance per session, and its capacity is the Substrate WorkerPool's"
	}
	return admission.Warnings{fmt.Sprintf("spec.replicas=%d has no effect: %s; it reports no replicas for an autoscaler to scale", *r, why)}
}

// hardwareWarnings says when spec.model.hardware disagrees with the ModelPool's: the pool's
// hardware is what serves the agent.
func (v *ManagedAgentCustomValidator) hardwareWarnings(ctx context.Context, ma *platformv1beta1.ManagedAgent) admission.Warnings {
	m := ma.Spec.Model
	if m.Hardware == nil || m.ModelPoolRef == "" {
		return nil
	}
	pool := &platformv1beta1.ModelPool{}
	if v.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: m.ModelPoolRef}, pool) != nil {
		return nil
	}
	if equality.Semantic.DeepEqual(m.Hardware, pool.Spec.Hardware) {
		return nil
	}
	return admission.Warnings{fmt.Sprintf("model.hardware differs from ModelPool %s's hardware, which is what serves this agent", pool.Name)}
}

// externalWarnings tells the author of an External agent what the platform does not do for it.
func (v *ManagedAgentCustomValidator) externalWarnings(ma *platformv1beta1.ManagedAgent) admission.Warnings {
	if ma.Spec.Harness.Type != platformv1beta1.HarnessTypeExternal {
		return nil
	}
	warnings := admission.Warnings{"harness.type External: guardrails apply at the gateway only, to the agent's requests and replies; its own model and tool calls run off the platform"}
	if ma.Spec.Harness.External != nil && ma.Spec.Harness.External.URL == "" {
		// A model client has no requests or replies at the gateway.
		warnings = admission.Warnings{"harness.type External with no url: a client of the platform's models only; guardrails (dlp, promptInjection) do not apply to its model calls unless its GuardrailPolicy's provider is intutic-proxy, and its budget is guardrails.costCeilingUSD"}
	}
	if ma.Spec.Guardrails.CostCeilingUSD != nil && ma.Spec.Model.Backend == "" {
		warnings = append(warnings, "guardrails.costCeilingUSD: an External agent without spec.model calls its own model, whose spend the platform cannot see or cap; the ceiling applies only to a key the platform issues")
	}
	return warnings
}

// kagentBYOEnvBudget is how many environment variables of its own a kagent byo Harness may carry.
// Substrate runs an actor with at most 32 (kagent core/internal/substrate/actor_template.go); kagent
// sets 11 itself (the egress trust bundle, its config and card, KAGENT_API_URL, the service
// version), one per MCP credential it injects, and up to 5 for telemetry when that is on.
const kagentBYOEnvBudget = 32 - 11 - 5

var digestPinned = regexp.MustCompile(`^[^[:space:]@]+@sha256:[a-f0-9]{64}$`)

// validateKagentBYO holds an agent that runs as a kagent 1.0 byo Harness (a harness of the
// platform's own with sandbox.enabled=false on kagent 1.0) to what kagent and the bridge need:
// an image that carries arc-kagent-bridge (a HarnessClass that says kagentBYO, or the author's
// word for a Custom image), pinned by digest; the harness's command; literal env values only;
// RemoteMCPServer tools only; and room in the actor's environment for the harness's variables, its gateway address and one
// credential per tool.
func (v *ManagedAgentCustomValidator) validateKagentBYO(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	h := ma.Spec.Harness
	if h.Type == platformv1beta1.HarnessTypeDeclarative || h.Type == platformv1beta1.HarnessTypeExternal || ma.Spec.Sandbox.IsEnabled() {
		return nil
	}
	var class *platformv1beta1.HarnessClass
	if harness.UsesClass(h.Type) {
		class = &platformv1beta1.HarnessClass{}
		if err := v.Client.Get(ctx, client.ObjectKey{Name: harness.ClassName(h.Type)}, class); err != nil {
			return denyf("harness.type %s: resolving HarnessClass %q: %v", h.Type, harness.ClassName(h.Type), err)
		}
		if !class.Spec.Capabilities.KagentBYO {
			return denyf("sandbox.enabled=false: on kagent 1.0 a %s harness runs as a kagent byo Harness only when its HarnessClass says so (capabilities.kagentBYO: its image carries arc-kagent-bridge); run it in agent-sandbox instead", h.Type)
		}
	}
	for _, t := range ma.Spec.Tools {
		if t.Kind != "RemoteMCPServer" {
			return denyf("tools[%q]: kind %s never reaches a kagent byo Harness (kagent 1.0 hands a runtime RemoteMCPServer tools only); bind it through a RemoteMCPServer, or run the agent in agent-sandbox", t.Name, t.Kind)
		}
	}
	c := harness.Resolve(h, class)
	if !digestPinned.MatchString(c.Image) {
		return denyf("sandbox.enabled=false: a kagent byo Harness runs a digest-pinned image, and %q is not (<repository>@sha256:<64 hex>; for a class, image.digest)", c.Image)
	}
	if len(c.Command) == 0 {
		return denyf("sandbox.enabled=false: a kagent byo Harness needs the harness's command (harness.command), which kagent runs after arc-kagent-bridge")
	}
	for _, e := range c.Env {
		if e.ValueFrom != nil {
			return denyf("harness.env %s: a kagent byo Harness takes literal values only (kagent refuses credential references for byo)", e.Name)
		}
	}
	if used := len(c.Env) + 1 + len(ma.Spec.Tools); used > kagentBYOEnvBudget {
		return denyf("a kagent byo Harness has room for %d environment variables of its own; this agent needs %d (%d in harness.env and its class's defaults, its gateway address, and one credential per tool)",
			kagentBYOEnvBudget, used, len(c.Env))
	}
	return nil
}

// validateHarnessClass resolves the HarnessClass a class type names, fail-closed, and holds the
// agent to what the class says its harness does: a UTCP tool needs a class that reads UTCP
// manuals. Asking for what the class does not use (tools it will not call, a workspace it does
// not work in) is admitted with a warning, since the agent still runs.
func (v *ManagedAgentCustomValidator) validateHarnessClass(ctx context.Context, ma *platformv1beta1.ManagedAgent) (admission.Warnings, error) {
	if !harness.UsesClass(ma.Spec.Harness.Type) {
		return nil, nil
	}
	name := harness.ClassName(ma.Spec.Harness.Type)
	class := &platformv1beta1.HarnessClass{}
	if err := v.Client.Get(ctx, client.ObjectKey{Name: name}, class); err != nil {
		return nil, denyf("harness.type %s: resolving HarnessClass %q: %v", ma.Spec.Harness.Type, name, err)
	}
	caps := class.Spec.Capabilities
	var warnings admission.Warnings
	for _, t := range ma.Spec.Tools {
		if t.Kind == platformv1beta1.ToolKindUTCP && !slices.Contains(caps.ToolProtocols, platformv1beta1.ToolProtocolUTCP) {
			return nil, denyf("tools[%q]: kind UTCP needs a harness that reads UTCP manuals, and HarnessClass %q does not list utcp in capabilities.toolProtocols", t.Name, name)
		}
	}
	if vendor := ma.Spec.Model.Vendor; ma.Spec.Model.Backend == platformv1beta1.ModelBackendVendor && vendor != nil &&
		!slices.Contains(caps.VendorModels, vendor.Name) {
		return nil, denyf("model.vendor %s: HarnessClass %q does not list %s in capabilities.vendorModels, so its harness does not speak that vendor's protocol",
			vendor.Name, name, vendor.Name)
	}
	if len(ma.Spec.Tools) > 0 && !caps.ToolCalling {
		warnings = append(warnings, fmt.Sprintf("HarnessClass %q does not call bound tools (capabilities.toolCalling is false): they are listed on the agent card only", name))
	}
	if ma.Spec.Sandbox.Workspace != nil && !caps.Workspace {
		warnings = append(warnings, fmt.Sprintf("HarnessClass %q does not work in a workspace (capabilities.workspace is false): sandbox.workspace is mounted but unused", name))
	}
	return warnings, nil
}

// validateVendorModel holds a vendor-hosted model (model.backend Vendor) to what makes it work:
// a class harness that speaks the vendor's protocol (validateHarnessClass checks the class lists
// the vendor), in the agent's own sandbox, whose egress gateway — run under a GuardrailPolicy —
// holds the credential and is the sandbox's one way out.
func validateVendorModel(ma *platformv1beta1.ManagedAgent) error {
	if ma.Spec.Model.Backend != platformv1beta1.ModelBackendVendor {
		return nil
	}
	if !harness.UsesClass(ma.Spec.Harness.Type) {
		return denyf("model.backend Vendor needs a catalog harness whose class lists the vendor in capabilities.vendorModels; harness.type %s has no class", ma.Spec.Harness.Type)
	}
	if !ma.Spec.Sandbox.IsEnabled() || ma.Spec.Sandbox.WarmPool != "" {
		return denyf("model.backend Vendor runs in the agent's own sandbox (sandbox enabled, no warmPool): its egress gateway is the sandbox's way to the vendor")
	}
	if ma.Spec.Guardrails.PolicyRef == "" {
		return denyf("model.backend Vendor needs guardrails.policyRef: the egress gateway that holds the vendor's credential runs under a GuardrailPolicy")
	}
	return nil
}

// validateSharedPoolImage requires the harness a shared pool runs to be the one the agent
// names. The pool's template is fixed, so an agent's image is not delivered to it: a Custom
// agent must name the image the pool already runs, and a catalog type, whose image is the
// platform's, cannot use a shared pool at all. Fail-closed: a pool or template that cannot be
// read denies the request.
func (v *ManagedAgentCustomValidator) validateSharedPoolImage(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	name := ma.Spec.Sandbox.WarmPool
	if ma.Spec.Harness.Type != platformv1beta1.HarnessTypeCustom {
		return denyf("sandbox.warmPool %q: a shared pool runs its own image, and a %s harness runs its HarnessClass's; leave warmPool empty", name, ma.Spec.Harness.Type)
	}
	pool := &unstructured.Unstructured{}
	pool.SetGroupVersionKind(sandbox.SandboxWarmPoolGVK)
	if err := v.Client.Get(ctx, client.ObjectKey{Namespace: ma.GetNamespace(), Name: name}, pool); err != nil {
		return denyf("resolving sandbox.warmPool %q: %v", name, err)
	}
	templateName, _, _ := unstructured.NestedString(pool.Object, "spec", "sandboxTemplateRef", "name")
	template := &unstructured.Unstructured{}
	template.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
	if err := v.Client.Get(ctx, client.ObjectKey{Namespace: ma.GetNamespace(), Name: templateName}, template); err != nil {
		return denyf("resolving sandbox.warmPool %q's template %q: %v", name, templateName, err)
	}
	image := sandbox.HarnessImage(template)
	if image != ma.Spec.Harness.Image {
		return denyf("sandbox.warmPool %q runs image %q, not harness.image %q; a shared pool's template is fixed, so name its image or leave warmPool empty for a pool built from yours",
			name, image, ma.Spec.Harness.Image)
	}
	return nil
}
