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
	"net"
	"net/url"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/internal/controller/subreconcilers"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/harness"
	"github.com/intutic/agent-idp/pkg/kagent"
	"github.com/intutic/agent-idp/pkg/substrate"
)

// reasonHarnessClassNotFound is the HarnessReady/SandboxReady reason when an agent's
// harness.type names a HarnessClass that does not exist.
const reasonHarnessClassNotFound = "HarnessClassNotFound"

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=harnessclasses,verbs=get;list;watch

// resolveHarnessContainer returns what ma's harness container runs: the agent's own image and
// settings for a Custom harness, or its HarnessClass's merged with them. A missing class is
// reported as an outcome, not an error: the agent waits for the class (the operator watches
// HarnessClasses and requeues the agents naming one) rather than failing reconcile forever.
func resolveHarnessContainer(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) (harness.Container, *subreconcilers.Outcome, error) {
	if !harness.UsesClass(ma.Spec.Harness.Type) {
		return harness.Resolve(ma.Spec.Harness, nil), nil, nil
	}
	name := harness.ClassName(ma.Spec.Harness.Type)
	class := &platformv1beta1.HarnessClass{}
	if err := c.Get(ctx, client.ObjectKey{Name: name}, class); err != nil {
		if apierrors.IsNotFound(err) {
			return harness.Container{}, &subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: reasonHarnessClassNotFound,
				Message: fmt.Sprintf("harness type %s runs the HarnessClass %s, which does not exist (kubectl get harnessclasses)", ma.Spec.Harness.Type, name)}, nil
		}
		return harness.Container{}, nil, fmt.Errorf("reading HarnessClass %s: %w", name, err)
	}
	return harness.Resolve(ma.Spec.Harness, class), nil, nil
}

// harnessA2APort is the port ma's sandbox serves the Agent Runtime Contract on: its class's
// a2aPort (a class whose container keeps 8080 for another protocol has a bridge on another), or
// harness.Port. A class that cannot be read is reported by the harness sub-reconciler; here it
// is the contract's port.
func harnessA2APort(ctx context.Context, c client.Reader, ma *platformv1beta1.ManagedAgent) int32 {
	if !harness.UsesClass(ma.Spec.Harness.Type) {
		return harness.Port
	}
	class := &platformv1beta1.HarnessClass{}
	if err := c.Get(ctx, client.ObjectKey{Name: harness.ClassName(ma.Spec.Harness.Type)}, class); err != nil {
		return harness.Port
	}
	return harness.A2APort(class)
}

// +kubebuilder:rbac:groups=api.kagent.dev,resources=agents;agenttemplates;harnesses,verbs=get;list;watch;create;update;patch;delete

// KagentHarnessReconciler implements the harness sub-reconciler for every harness the
// platform routes through kagent: a Declarative Agent (kagent's own runtime), or a harness of
// the platform's own on the harness's image — the agent's own for Custom, its HarnessClass's
// for a class type — as a kagent 1.0 byo Harness that runs arc-kagent-bridge in front of it. With sandbox.enabled, SandboxReconciler owns the harness.
type KagentHarnessReconciler struct {
	Client  client.Client
	Applier *Applier

	// BaseURLOverride is passed straight through to BuildBYOAgent's AGENTIDP_MODEL_BASE_URL
	// env var for Custom harnesses — see KagentModelReconciler's field doc for why this
	// exists and its production lifetime (until M7's router).
	BaseURLOverride string

	// Kagent carries the kagent API, the namespace kagent-controller runs in, and the Harness
	// inputs.
	Kagent KagentOptions

	// GatewayName/GatewayNamespace, when both set, are threaded into BuildBYOAgent as the
	// harness's AGENTIDP_A2A_URL env var (see harness.BuildEnv's doc) — computed here via
	// gateway.Endpoint rather than waiting for GatewayReconciler to actually run, since
	// it's a pure function of already-known values. Empty GatewayName disables this (no
	// gateway configured for this install), matching GatewayReconciler's own gate.
	GatewayName      string
	GatewayNamespace string
}

var _ subreconcilers.SubReconciler = (*KagentHarnessReconciler)(nil)

func (r *KagentHarnessReconciler) Name() string { return facetHarness }

func (r *KagentHarnessReconciler) ConditionType() string {
	return platformv1beta1.ConditionHarnessReady
}

func (r *KagentHarnessReconciler) Reconcile(ctx context.Context, ma *platformv1beta1.ManagedAgent) (subreconcilers.Outcome, error) {
	// The scale subresource (status.replicas, status.selector) reflects a runtime that has
	// replicas, and none here does: kagent runs one instance per session, an agent sandbox is one
	// pod by design, and an External agent runs elsewhere. An autoscaler pointed at it has nothing
	// to act on.
	ma.Status.Replicas, ma.Status.Selector = 0, ""
	if isExternal(ma) {
		// Nothing runs: the agent's own URL is its upstream, which the gateway facet fronts.
		ma.Status.Endpoint = ma.Spec.Harness.External.URL
		return subreconcilers.NotRequested(reasonExternalHarness), nil
	}
	// A sandboxed harness runs directly inside an agent-sandbox Sandbox (SandboxReconciler
	// owns it end-to-end, including ma.Status.Endpoint) — kagent has no role for it. Without
	// this check, a Custom harness with sandbox.enabled=true got BOTH a kagent BYO
	// Deployment AND a Sandbox pod (found live, kind, Aug 2026): wasted resources, and
	// whichever sub-reconciler ran last on a given pass clobbered the other's
	// ma.Status.Endpoint value.
	if ma.Spec.Sandbox.IsEnabled() {
		return subreconcilers.NotRequested("SandboxOwnsHarness"), nil
	}

	resolvedTools, err := resolveAgentTools(ctx, r.Client, r.Kagent.API, ma)
	if err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("resolving tools: %w", err)
	}
	return r.reconcileV1alpha3(ctx, ma, resolvedTools)
}

// reconcileV1alpha3 is the harness facet against kagent 1.0's API: one Harness (kagent's own
// ADK runtime in a Substrate worker pool) admitting one AgentTemplate, both rendered from the
// ManagedAgent (docs/roadmap/kagent-v1-mapping.md, decision (a)). Readiness is the template's
// status entry for that harness. The endpoint is the kagent controller's gRPC port — under
// v1alpha3 no per-agent Service exists; invocation goes through a Session, which the
// gateway facet handles.
func (r *KagentHarnessReconciler) reconcileV1alpha3(
	ctx context.Context, ma *platformv1beta1.ManagedAgent, resolvedTools []resolvedAgentTool,
) (subreconcilers.Outcome, error) {
	class, classOutcome, err := agentSandboxClass(ctx, r.Client, ma)
	if err != nil || classOutcome != nil {
		return ptrOutcome(classOutcome), err
	}
	inputs := r.Kagent.harnessInputs()
	inputs.WorkerPool = r.Kagent.workerPoolFor(class)
	inputs.SnapshotLocation = r.Kagent.snapshotLocationFor(class)
	if err := inputs.Validate(); err != nil {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "KagentV1alpha3Misconfigured", Message: err.Error()}, nil
	}
	// kagent resolves the Harness's workerPoolRef in THIS namespace (found live 2026-09-23). The
	// Workspace reconciler creates that pool when the namespace is bound to a Tenant; without it
	// kagent's own ResolvedRefs failure is far less legible than saying so here.
	pool := &unstructured.Unstructured{}
	pool.SetGroupVersionKind(substrate.WorkerPoolGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: inputs.WorkerPool}, pool); err != nil {
		if apierrors.IsNotFound(err) {
			msg := fmt.Sprintf("no Substrate WorkerPool %q in namespace %s: create a Workspace (spec.tenantRef) for this namespace so the operator provisions it", inputs.WorkerPool, ma.Namespace)
			if class != nil {
				msg = fmt.Sprintf("no Substrate WorkerPool %q in namespace %s yet: the namespace's Workspace creates it for SandboxClass %s (see its SandboxClassPoolsReady condition)", inputs.WorkerPool, ma.Namespace, class.Name)
			}
			return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "WorkerPoolMissing", Message: msg}, nil
		}
		return subreconcilers.Outcome{}, fmt.Errorf("reading WorkerPool %s/%s: %w", ma.Namespace, inputs.WorkerPool, err)
	}
	var harnessObj *unstructured.Unstructured
	if ma.Spec.Harness.Type == platformv1beta1.HarnessTypeDeclarative {
		if harnessObj, err = kagent.BuildKagentHarness(r.Kagent.API, ma, inputs); err != nil {
			return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "KagentV1alpha3Misconfigured", Message: err.Error()}, nil
		}
	} else {
		// A harness of the platform's own, as a kagent byo Harness: its image runs
		// arc-kagent-bridge, which serves kagent's side and runs the harness behind it.
		hc, missing, herr := resolveHarnessContainer(ctx, r.Client, ma)
		if herr != nil {
			return subreconcilers.Outcome{}, herr
		}
		if missing != nil {
			return *missing, nil
		}
		if harnessObj, err = kagent.BuildBYOHarness(r.Kagent.API, ma, inputs, hc, r.a2aURL(ma)); err != nil {
			return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "KagentBYOHarnessInvalid", Message: err.Error()}, nil
		}
	}
	tools, dropped := mcpToolsV1alpha3(resolvedTools)
	template, err := kagent.BuildAgentTemplate(r.Kagent.API, ma, tools)
	if err != nil {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "KagentV1alpha3Misconfigured", Message: err.Error()}, nil
	}
	agent, err := kagent.BuildAgent(r.Kagent.API, ma)
	if err != nil {
		return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "KagentV1alpha3Misconfigured", Message: err.Error()}, nil
	}
	// The Agent last: kagent compiles it against the Harness and AgentTemplate it names.
	for _, obj := range []*unstructured.Unstructured{harnessObj, template, agent} {
		if err := r.Applier.Apply(ctx, obj, ma); err != nil {
			return subreconcilers.Outcome{}, fmt.Errorf("applying %s: %w", obj.GetKind(), err)
		}
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(r.Kagent.API.AgentGVK())
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(agent), live); err != nil {
		return subreconcilers.Outcome{}, fmt.Errorf("reading back Agent: %w", err)
	}
	ma.Status.Endpoint = kagent.ControllerGRPCEndpoint(r.Kagent.namespace())

	notes := ""
	if len(dropped) > 0 {
		notes += fmt.Sprintf("; tools %v dropped (kagent v1alpha3 admits only RemoteMCPServer tools)", dropped)
	}
	if short := shortToolHosts(resolvedTools); len(short) > 0 {
		notes += fmt.Sprintf("; tools %v use a short host name, which Substrate's egress cannot resolve (use <service>.<namespace>.svc.cluster.local)", short)
	}
	if ma.Spec.Replicas != nil {
		notes += "; spec.replicas ignored (capacity is the Substrate WorkerPool's)"
	}
	ready, revision, msg := kagent.AgentReadyV1(live)
	if ready {
		return subreconcilers.Outcome{Status: metav1.ConditionTrue, Reason: "AgentReady",
			Message: strings.TrimPrefix("revision "+revision+notes, "revision ")}, nil
	}
	return subreconcilers.Outcome{Status: metav1.ConditionFalse, Reason: "AgentNotReady", Message: msg + notes}, nil
}

// shortToolHosts names the RemoteMCPServer tools whose URL host is a bare or partial Service name.
// kagent 1.0's runtime reaches tools through Substrate's egress gateway, which allows and resolves
// only the full DNS names an egress policy lists, so such a tool cannot be reached from the agent.
func shortToolHosts(resolved []resolvedAgentTool) []string {
	var short []string
	for _, rt := range resolved {
		if rt.Kind != toolRefKindRemoteMCPServer {
			continue
		}
		u, err := url.Parse(rt.URL)
		if err != nil || u.Hostname() == "" {
			continue
		}
		// A bare name, or one ending in .svc, is certainly a cluster-internal short name;
		// <service>.<namespace> cannot be told apart from a public domain, so it is left alone.
		if host := u.Hostname(); host != "localhost" && net.ParseIP(host) == nil && (!strings.Contains(host, ".") || strings.HasSuffix(host, ".svc")) {
			short = append(short, rt.Name)
		}
	}
	return short
}

// Teardown removes what this facet rendered for ma, whatever its harness type: a class-type agent
// runs through kagent too (a byo Harness) and leaves those behind when it moves into agent-sandbox.
func (r *KagentHarnessReconciler) Teardown(ctx context.Context, ma *platformv1beta1.ManagedAgent) error {
	for _, obj := range []struct {
		gvk  schema.GroupVersionKind
		name string
	}{{r.Kagent.API.AgentGVK(), kagent.AgentName(ma)}, {r.Kagent.API.AgentTemplateGVK(), kagent.AgentTemplateName(ma)}, {r.Kagent.API.HarnessGVK(), kagent.HarnessName(ma)}} {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(obj.gvk)
		u.SetName(obj.name)
		u.SetNamespace(ma.Namespace)
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, u)); err != nil {
			return err
		}
	}
	return nil
}

// a2aURL returns the AGENTIDP_A2A_URL value to inject into ma's harness container — see
// this type's GatewayName field doc.
func (r *KagentHarnessReconciler) a2aURL(ma *platformv1beta1.ManagedAgent) string {
	if r.GatewayName == "" {
		return ""
	}
	return gateway.Endpoint(r.GatewayName, r.GatewayNamespace, ma.Namespace, ma.Name)
}
