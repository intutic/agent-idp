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
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/sandboxclass"
	"github.com/intutic/agent-idp/pkg/substrate"
)

const (
	// sandboxClassRecheck is how often a class is checked again: its backend (a RuntimeClass, a
	// SandboxConfig, a KVM node) is not watched, so a class becomes Ready within this of it
	// appearing, and stops being Ready within this of it going.
	sandboxClassRecheck         = 5 * time.Minute
	sandboxClassRecheckNotReady = 30 * time.Second
)

// SandboxClassReconciler decides whether a SandboxClass's backend is installed on this cluster
// and says so in its Ready condition. It creates nothing: the pools a Substrate class needs are
// the Workspace reconciler's, per namespace.
type SandboxClassReconciler struct {
	client.Client
	// Reader is an uncached reader: the backends checked here (RuntimeClasses, SandboxConfigs,
	// Nodes, kagent's pool) are read only every few minutes, and a cached read of a kind whose CRD
	// is missing would fail to start an informer instead of answering "not installed".
	Reader client.Reader
	// Mapper says whether an API (SandboxClaim, WorkerPool) is served.
	Mapper meta.RESTMapper
	Kagent KagentOptions
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=sandboxclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=sandboxclasses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=node.k8s.io,resources=runtimeclasses,verbs=get
// +kubebuilder:rbac:groups=ate.dev,resources=sandboxconfigs,verbs=get;list
// +kubebuilder:rbac:groups="",resources=nodes,verbs=list
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get

// Reconcile sets Ready from what is installed.
func (r *SandboxClassReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	class := &platformv1beta1.SandboxClass{}
	if err := r.Get(ctx, req.NamespacedName, class); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	reason, msg, err := r.check(ctx, class)
	if err != nil {
		return ctrl.Result{}, err
	}
	status, requeue := metav1.ConditionTrue, sandboxClassRecheck
	if reason != "BackendInstalled" {
		status, requeue = metav1.ConditionFalse, sandboxClassRecheckNotReady
	}
	before := class.Status.DeepCopy()
	setCondition(&class.Status.Conditions, class.Generation, sandboxclass.ConditionReady, status, reason, msg)
	class.Status.ObservedGeneration = class.Generation
	if !equalStatus(before, &class.Status) {
		if err := r.Status().Update(ctx, class); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

func equalStatus(a, b *platformv1beta1.SandboxClassStatus) bool {
	if a.ObservedGeneration != b.ObservedGeneration || len(a.Conditions) != len(b.Conditions) {
		return false
	}
	for i := range a.Conditions {
		x, y := a.Conditions[i], b.Conditions[i]
		if x.Type != y.Type || x.Status != y.Status || x.Reason != y.Reason || x.Message != y.Message || x.ObservedGeneration != y.ObservedGeneration {
			return false
		}
	}
	return true
}

// check returns the Ready reason and message: "BackendInstalled" when the class can run here.
func (r *SandboxClassReconciler) check(ctx context.Context, class *platformv1beta1.SandboxClass) (string, string, error) {
	switch class.Spec.Provider {
	case platformv1beta1.SandboxProviderAgentSandbox:
		return r.checkAgentSandbox(ctx, class.Spec.AgentSandbox, class.Spec.Isolation)
	case platformv1beta1.SandboxProviderSubstrate:
		return r.checkSubstrate(ctx, class)
	case platformv1beta1.SandboxProviderExternal:
		return r.checkExternal(ctx, class)
	}
	return "UnknownProvider", fmt.Sprintf("provider %q is not one this operator runs", class.Spec.Provider), nil
}

// checkExternal: the provider's kinds are served and carry the contract, the template exists, and
// the provider's controller is Available.
func (r *SandboxClassReconciler) checkExternal(ctx context.Context, class *platformv1beta1.SandboxClass) (string, string, error) {
	ext := class.Spec.External
	if ext == nil {
		return "Invalid", "provider external needs spec.external", nil
	}
	kinds, problem, err := sandboxclass.ResolveExternal(ctx, r.Reader, r.Mapper, ext)
	if err != nil || problem != nil {
		return reasonOf(problem), messageOf(problem), err
	}
	if _, problem, err := sandboxclass.ExternalTemplate(ctx, r.Reader, kinds, ext.TemplateRef); err != nil || problem != nil {
		return reasonOf(problem), messageOf(problem), err
	}
	ok, err := sandboxclass.ControllerAvailable(ctx, r.Reader, kinds.Controller)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return sandboxclass.ReasonControllerUnavailable, fmt.Sprintf("provider %s's controller %s is not Available", ext.ControllerName, kinds.Controller), nil
	}
	return "BackendInstalled", "", nil
}

func reasonOf(p *sandboxclass.Problem) string {
	if p == nil {
		return ""
	}
	return p.Reason
}

func messageOf(p *sandboxclass.Problem) string {
	if p == nil {
		return ""
	}
	return p.Message
}

func (r *SandboxClassReconciler) served(gvk schema.GroupVersionKind) (bool, error) {
	if _, err := r.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (r *SandboxClassReconciler) checkAgentSandbox(ctx context.Context, spec *platformv1beta1.SandboxClassAgentSandbox, isolation string) (string, string, error) {
	if ok, err := r.served(sandbox.SandboxClaimGVK); err != nil || !ok {
		return "AgentSandboxNotInstalled", "agent-sandbox is not installed here (no SandboxClaim API)", err
	}
	rc := &nodev1.RuntimeClass{}
	if err := r.Reader.Get(ctx, client.ObjectKey{Name: spec.RuntimeClassName}, rc); err != nil {
		if apierrors.IsNotFound(err) {
			return "RuntimeClassMissing", fmt.Sprintf("RuntimeClass %s does not exist here", spec.RuntimeClassName), nil
		}
		return "", "", fmt.Errorf("reading RuntimeClass %s: %w", spec.RuntimeClassName, err)
	}
	if hostKernelHandlers[rc.Handler] && isolation != platformv1beta1.SandboxIsolationHostKernel {
		return "IsolationMismatch", fmt.Sprintf("RuntimeClass %s runs handler %s, which shares the host kernel: set isolation: HostKernel, or name a sandboxing RuntimeClass", rc.Name, rc.Handler), nil
	}
	matching, err := r.nodesFor(ctx, rc)
	if err != nil {
		return "", "", err
	}
	if rc.Handler == gvisorHandler {
		if v, unsupported := crioWithoutGVisor(matching); unsupported {
			return "RuntimeUnsupportedByNodeRuntime", fmt.Sprintf("RuntimeClass %s runs gVisor (handler runsc), and the nodes it selects run %s: gVisor under CRI-O needs CRI-O %s or later. "+
				"Use a Kata RuntimeClass, or an Agent Substrate gVisor class, which runs gVisor itself", rc.Name, v, minCRIOForGVisor), nil
		}
	}
	msg := fmt.Sprintf("agent-sandbox under RuntimeClass %s (handler %s)", rc.Name, rc.Handler)
	if len(matching) == 0 && rc.Scheduling != nil && len(rc.Scheduling.NodeSelector) > 0 {
		// Still Ready: a class that is not Ready creates no pod, and a node pool scaling from zero
		// would then never get its first node.
		msg += fmt.Sprintf("; no node matches its nodeSelector %v now", rc.Scheduling.NodeSelector)
	}
	return "BackendInstalled", msg, nil
}

// gvisorHandler is gVisor's CRI handler; minCRIOForGVisor the first CRI-O that runs it
// (runtime_type "vm" with containerd-shim-runsc-v1, cri-o#9974).
const (
	gvisorHandler    = "runsc"
	minCRIOForGVisor = "1.37"
)

// nodesFor lists the nodes rc's pods may run on (all nodes when it selects none).
func (r *SandboxClassReconciler) nodesFor(ctx context.Context, rc *nodev1.RuntimeClass) ([]corev1.Node, error) {
	nodes := &corev1.NodeList{}
	opts := []client.ListOption{}
	if rc.Scheduling != nil && len(rc.Scheduling.NodeSelector) > 0 {
		opts = append(opts, client.MatchingLabels(rc.Scheduling.NodeSelector))
	}
	if err := r.Reader.List(ctx, nodes, opts...); err != nil {
		return nil, fmt.Errorf("listing nodes: %w", err)
	}
	return nodes.Items, nil
}

// crioWithoutGVisor reports whether every one of nodes (at least one) runs a CRI-O older than
// minCRIOForGVisor, and the first such runtime version.
func crioWithoutGVisor(nodes []corev1.Node) (string, bool) {
	if len(nodes) == 0 {
		return "", false
	}
	for i := range nodes {
		v := nodes[i].Status.NodeInfo.ContainerRuntimeVersion
		ver, ok := strings.CutPrefix(v, "cri-o://")
		if !ok || !versionBelow(ver, minCRIOForGVisor) {
			return "", false
		}
	}
	return nodes[0].Status.NodeInfo.ContainerRuntimeVersion, true
}

// versionBelow reports whether the major.minor of a dotted version is below want's ("1.37"). A
// version it cannot read is not below: the class is then not refused on a guess.
func versionBelow(v, want string) bool {
	parse := func(s string) (int, int, bool) {
		parts := strings.SplitN(s, ".", 3)
		if len(parts) < 2 {
			return 0, 0, false
		}
		maj, err1 := strconv.Atoi(parts[0])
		minor, err2 := strconv.Atoi(parts[1])
		return maj, minor, err1 == nil && err2 == nil
	}
	vm, vn, ok := parse(v)
	wm, wn, _ := parse(want)
	return ok && (vm < wm || (vm == wm && vn < wn))
}

// hostKernelHandlers are the CRI handlers known to run containers on the host kernel. A class
// asserting Sandboxed isolation over one of them (the chart's dev stand-in maps "gvisor" to runc)
// is not Ready, so a tenant that requires isolation is never handed one.
var hostKernelHandlers = map[string]bool{"runc": true, "crun": true}

func (r *SandboxClassReconciler) checkSubstrate(ctx context.Context, class *platformv1beta1.SandboxClass) (string, string, error) {
	spec := class.Spec.Substrate
	if ok, err := r.served(substrate.WorkerPoolGVK); err != nil || !ok {
		return "SubstrateNotInstalled", "Agent Substrate is not installed here (no WorkerPool API)", err
	}
	// The class's pools copy kagent's image and SandboxConfig where they name none, so the check
	// reads kagent's pool first and checks what the pools will really run.
	source := &unstructured.Unstructured{}
	source.SetGroupVersionKind(substrate.WorkerPoolGVK)
	key := client.ObjectKey{Namespace: r.Kagent.namespace(), Name: r.Kagent.workerPool()}
	if err := r.Reader.Get(ctx, key, source); err != nil {
		if !apierrors.IsNotFound(err) {
			return "", "", fmt.Errorf("reading WorkerPool %s: %w", key, err)
		}
		if spec.WorkerImage == "" {
			return "KagentPoolMissing", fmt.Sprintf("workerImage is unset and kagent's WorkerPool %s, whose image it would take, does not exist", key), nil
		}
		source = nil
	}
	effective := *spec
	if source != nil {
		pc := substrate.PoolClass{Name: class.Name, SandboxClass: spec.SandboxClass, Config: spec.SandboxConfig, WorkerImage: spec.WorkerImage}
		if _, err := substrate.BuildClassWorkerPool("check", "check", pc, source, 1); err != nil {
			return "WorkerImageUnset", err.Error(), nil
		}
		if sourceClass, sourceConfig := substrate.SourceClass(source); effective.SandboxConfig == "" && sourceClass == spec.SandboxClass {
			effective.SandboxConfig = sourceConfig
		}
	}
	config, reason, msg, err := r.sandboxConfig(ctx, &effective)
	if config == "" {
		return reason, msg, err
	}
	if reason, msg := r.checkSnapshotLocation(spec.SnapshotLocation); reason != "" {
		return reason, msg, nil
	}
	if spec.SandboxClass == platformv1beta1.SubstrateSandboxClassMicroVM {
		nodes := &corev1.NodeList{}
		if err := r.Reader.List(ctx, nodes); err != nil {
			return "", "", fmt.Errorf("listing nodes: %w", err)
		}
		kvm := 0
		for i := range nodes.Items {
			if q, ok := nodes.Items[i].Status.Allocatable[substrate.KVMResource]; ok && !q.IsZero() {
				kvm++
			}
		}
		if kvm == 0 {
			return "NoKVMNode", fmt.Sprintf("no node offers %s: microvm workers need /dev/kvm (bare metal or nested virtualisation)", substrate.KVMResource), nil
		}
		return "BackendInstalled", fmt.Sprintf("Substrate microvm with SandboxConfig %s on %d KVM nodes", config, kvm), nil
	}
	return "BackendInstalled", fmt.Sprintf("Substrate %s with SandboxConfig %s", spec.SandboxClass, config), nil
}

// checkSnapshotLocation says why a class's snapshotLocation cannot be used here ("" when it can).
// Substrate stores every location through the install's one storage back-end, so the scheme must
// be the default location's; and it keeps each owner's snapshots under <location>/atespaces/, so
// no segment may be "atespaces".
func (r *SandboxClassReconciler) checkSnapshotLocation(loc string) (string, string) {
	if loc == "" {
		return "", ""
	}
	scheme, rest, _ := strings.Cut(loc, "://")
	def, _, _ := strings.Cut(r.Kagent.SnapshotLocation, "://")
	if def == "" || !strings.EqualFold(scheme, def) {
		return "SnapshotLocationSchemeMismatch", fmt.Sprintf("snapshotLocation %s uses %s://, and this install stores snapshots through %q (KAGENT_SNAPSHOT_LOCATION): Substrate serves one storage back-end per install",
			loc, scheme, r.Kagent.SnapshotLocation)
	}
	for seg := range strings.SplitSeq(rest, "/") {
		if strings.EqualFold(seg, "atespaces") {
			return "SnapshotLocationInvalid", fmt.Sprintf("snapshotLocation %s has a segment %q, which Substrate reserves", loc, seg)
		}
	}
	return "", ""
}

// sandboxConfig returns the SandboxConfig a pool of spec's class would run: the one it names, or
// its class's default. An empty name comes with the Ready reason and message saying why.
func (r *SandboxClassReconciler) sandboxConfig(ctx context.Context, spec *platformv1beta1.SandboxClassSubstrate) (string, string, string, error) {
	classOf := func(u *unstructured.Unstructured) string {
		if c, _, _ := unstructured.NestedString(u.Object, "spec", "sandboxClass"); c != "" {
			return c
		}
		return substrate.SandboxConfigDefaultClass
	}
	if spec.SandboxConfig != "" {
		cfg := &unstructured.Unstructured{}
		cfg.SetGroupVersionKind(substrate.SandboxConfigGVK)
		if err := r.Reader.Get(ctx, client.ObjectKey{Name: spec.SandboxConfig}, cfg); err != nil {
			if apierrors.IsNotFound(err) {
				return "", "SandboxConfigMissing", fmt.Sprintf("SandboxConfig %s does not exist here", spec.SandboxConfig), nil
			}
			return "", "", "", fmt.Errorf("reading SandboxConfig %s: %w", spec.SandboxConfig, err)
		}
		if c := classOf(cfg); c != spec.SandboxClass {
			return "", "SandboxConfigClassMismatch", fmt.Sprintf("SandboxConfig %s is for class %s, not %s", spec.SandboxConfig, c, spec.SandboxClass), nil
		}
		return spec.SandboxConfig, "", "", nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(substrate.SandboxConfigGVK.GroupVersion().WithKind("SandboxConfigList"))
	if err := r.Reader.List(ctx, list); err != nil {
		return "", "", "", fmt.Errorf("listing SandboxConfigs: %w", err)
	}
	for i := range list.Items {
		cfg := &list.Items[i]
		if classOf(cfg) == spec.SandboxClass && cfg.GetAnnotations()[substrate.SandboxConfigDefaultAnnotation] == "true" {
			return cfg.GetName(), "", "", nil
		}
	}
	return "", "SandboxConfigMissing", fmt.Sprintf("no SandboxConfig of class %s is annotated %s=true here; name one in spec.substrate.sandboxConfig",
		spec.SandboxClass, substrate.SandboxConfigDefaultAnnotation), nil
}

// SetupWithManager reconciles SandboxClasses on spec changes; the backends are re-checked on a timer.
func (r *SandboxClassReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.SandboxClass{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("sandboxclass").
		Complete(r)
}
