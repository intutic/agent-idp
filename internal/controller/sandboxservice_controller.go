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
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/netpolicy"
	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/sandboxserver"
	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
)

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=sandboxservices,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=sandboxservices/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;update;patch;delete

// sandboxServiceResync recounts a service's sandboxes, which come and go without touching it.
const sandboxServiceResync = time.Minute

// Ready reasons on a SandboxService.
const (
	reasonSandboxServiceNotConfigured = "NotConfigured"
	reasonSandboxServiceInvalid       = "Invalid"
	reasonSandboxServiceStarting      = "Starting"
	reasonSandboxServiceServing       = "Serving"
)

// SandboxServiceReconciler runs each SandboxService: its sandboxes' template and pool, and the
// server (cmd/sandbox-server) that turns the product's calls into commands in them.
type SandboxServiceReconciler struct {
	Client  client.Client
	Applier *Applier
	// Image is cmd/sandbox-server's image (SANDBOX_SERVER_IMAGE); empty renders nothing and says so.
	Image string
	// ExecImage is cmd/sandbox-exec's image (SANDBOX_EXEC_IMAGE), the daemon every sandbox runs.
	ExecImage string
	// GatewayName and GatewayNamespace locate the shared Gateway an exposed service is served on.
	GatewayName, GatewayNamespace string
	// NATSImage is the NATS server a codeMode service runs (SANDBOX_NATS_IMAGE).
	NATSImage string
	// APIServerEgress lets the server through a default-deny to the API server.
	APIServerEgress netpolicy.APIServerEgress
	// Substrate is Agent Substrate's API, called with the operator's pod certificate (nil without
	// Substrate); Relay the operator's relay to its router; Kagent names the class pools. A service
	// on a sandbox class needs all three.
	Substrate ateapipb.ControlClient
	Relay     SubstrateRelayOptions
	Kagent    KagentOptions
	// SubstrateExecImage is ExecImage pinned by digest (SANDBOX_EXEC_SUBSTRATE_IMAGE), as actors need.
	SubstrateExecImage string
	// AssignedIDs is true where the cluster assigns pods' user and fsGroup (OpenShift).
	AssignedIDs bool
	// RuntimeClassNames maps spec.runtime to this cluster's RuntimeClass (SANDBOX_RUNTIME_CLASS_NAMES).
	RuntimeClassNames map[string]string
	// Mapper resolves an external class's provider kinds (nil: no external classes).
	Mapper meta.RESTMapper
}

func (r *SandboxServiceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ss := &platformv1beta1.SandboxService{}
	if err := r.Client.Get(ctx, req.NamespacedName, ss); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if stop, err := r.finalizeSubstrate(ctx, ss); stop || err != nil {
		if err == nil && !ss.DeletionTimestamp.IsZero() && controllerutil.ContainsFinalizer(ss, substrateActorsFinalizer) {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	ready, reason, msg, err := r.render(ctx, ss)
	if err != nil {
		return ctrl.Result{}, err
	}
	active, err := r.active(ctx, ss)
	if err != nil {
		return ctrl.Result{}, err
	}
	before := ss.Status.DeepCopy()
	st := metav1.ConditionFalse
	if ready {
		st = metav1.ConditionTrue
	}
	setCondition(&ss.Status.Conditions, ss.Generation, "Ready", st, reason, msg)
	ss.Status.ObservedGeneration = ss.Generation
	ss.Status.ActiveSandboxes = active
	ss.Status.URL, ss.Status.ExternalURL, ss.Status.CodeModeURL = "", "", ""
	if ready {
		ss.Status.URL = sandboxserver.URL(ss)
		if ss.Spec.Expose {
			ss.Status.ExternalURL = sandboxserver.ExternalURL(r.options(), ss.Namespace, ss.Name)
		}
		if ss.Spec.CodeMode {
			ss.Status.CodeModeURL = sandboxserver.CodeModeURL(ss)
		}
	}
	if !equality.Semantic.DeepEqual(before, &ss.Status) {
		if err := r.Client.Status().Update(ctx, ss); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	return ctrl.Result{RequeueAfter: sandboxServiceResync}, nil
}

func (r *SandboxServiceReconciler) render(ctx context.Context, ss *platformv1beta1.SandboxService) (bool, string, string, error) {
	if r.Image == "" || r.ExecImage == "" {
		return false, reasonSandboxServiceNotConfigured, "this operator runs without the sandbox server and exec images (SANDBOX_SERVER_IMAGE, SANDBOX_EXEC_IMAGE)", nil
	}
	if err := r.ensureToken(ctx, ss); err != nil {
		return false, "", "", err
	}
	o := r.options()
	class, reason, msg, err := r.classOptions(ctx, ss, &o)
	if err != nil || reason != "" {
		return false, reason, msg, err
	}
	if msg := r.refuseRoot(ss, class); msg != "" {
		return false, reasonSandboxServiceInvalid, msg, nil
	}
	if msg, err := r.refuseDocker(ctx, ss, o); err != nil || msg != "" {
		return false, reasonSandboxServiceInvalid, msg, err
	}
	objs, err := sandboxserver.Build(ss, o)
	if err != nil {
		return false, reasonSandboxServiceInvalid, err.Error(), nil
	}
	apiServer, err := r.APIServerEgress.Build(ss.Namespace, sandboxserver.ServerName(ss.Name)+"-apiserver",
		map[string]string{sandboxserver.LabelServer: ss.Name})
	if err != nil {
		return false, "", "", err
	}
	for _, obj := range []client.Object{objs.Template, objs.WarmPool, objs.SandboxesNetworkPolicy, objs.ServiceAccount, objs.Role,
		objs.RoleBinding, objs.ServerNetworkPolicy, apiServer, objs.Service, objs.Deployment} {
		if isNil(obj) { // a sandbox class renders no SandboxTemplate, pool or sandbox policy
			continue
		}
		if err := r.Applier.Apply(ctx, obj, ss); err != nil {
			return false, "", "", fmt.Errorf("applying %s %s: %w", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName(), err)
		}
	}
	if err := r.reconcileRoute(ctx, ss, objs.Route); err != nil {
		return false, "", "", err
	}
	if err := r.reconcileNATS(ctx, ss, objs.NATS); err != nil {
		return false, "", "", err
	}
	if objs.NATS != nil {
		nats := &appsv1.Deployment{}
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(objs.NATS.Deployment), nats); err != nil {
			return false, "", "", client.IgnoreNotFound(err)
		}
		if nats.Status.AvailableReplicas < 1 {
			return false, reasonSandboxServiceStarting, "Code Mode's NATS " + nats.Name + " is not available yet", nil
		}
	}
	live := &appsv1.Deployment{}
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(objs.Deployment), live); err != nil {
		return false, "", "", client.IgnoreNotFound(err)
	}
	if live.Status.ObservedGeneration < live.Generation || live.Status.UpdatedReplicas < 1 || live.Status.AvailableReplicas < 1 {
		return false, reasonSandboxServiceStarting, "sandbox server " + live.Name + " is not available yet", nil
	}
	// Only once no server runs an older template may unused older templates go.
	if o.Substrate != nil && live.Status.UpdatedReplicas == live.Status.Replicas {
		if err := r.pruneTemplates(ctx, ss, o.Substrate.Template); err != nil {
			return false, "", "", err
		}
	}
	return true, reasonSandboxServiceServing, "", nil
}

// classOptions fills o from ss's class, if it names one: a Substrate class's actors, an external
// class's provider kinds, or an agent-sandbox class's RuntimeClass. A reason says why ss cannot
// serve on it.
func (r *SandboxServiceReconciler) classOptions(ctx context.Context, ss *platformv1beta1.SandboxService, o *sandboxserver.Options) (
	*platformv1beta1.SandboxClass, string, string, error) {
	class, problem, err := serviceClass(ctx, r.Client, ss)
	switch {
	case err != nil:
		return nil, "", "", err
	case problem != nil:
		return nil, problem.Reason, problem.Message, nil
	case class != nil && class.Spec.Provider == platformv1beta1.SandboxProviderSubstrate:
		sub, reason, msg, err := r.substrateOptions(ctx, ss, class)
		if sub == nil || err != nil {
			return nil, reason, msg, err
		}
		o.Substrate = sub
	case class != nil && class.Spec.Provider == platformv1beta1.SandboxProviderExternal:
		ext, reason, msg, err := r.externalOptions(ctx, ss, class)
		if ext == nil || err != nil {
			return nil, reason, msg, err
		}
		o.External = ext
	case class != nil:
		// An agent-sandbox class: its RuntimeClass, as written, in place of spec.runtime.
		o.RuntimeClassName = class.Spec.AgentSandbox.RuntimeClassName
	}
	return class, "", "", nil
}

func (r *SandboxServiceReconciler) options() sandboxserver.Options {
	return sandboxserver.Options{ServerImage: r.Image, ExecImage: r.ExecImage, GatewayName: r.GatewayName, GatewayNamespace: r.GatewayNamespace,
		NATSImage: r.NATSImage, AssignedIDs: r.AssignedIDs, RuntimeClassNames: r.RuntimeClassNames}
}

// reconcileNATS runs a codeMode service's NATS, its users' passwords minted once; without codeMode
// it removes them.
func (r *SandboxServiceReconciler) reconcileNATS(ctx context.Context, ss *platformv1beta1.SandboxService, nats *sandboxserver.NATSObjects) error {
	name := sandboxserver.NATSName(ss.Name)
	if nats == nil {
		for _, obj := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}, &corev1.ConfigMap{}, &networkingv1.NetworkPolicy{}, &corev1.Secret{}} {
			obj.SetNamespace(ss.Namespace)
			obj.SetName(name)
			if _, ok := obj.(*corev1.Secret); ok {
				obj.SetName(sandboxserver.NATSSecretName(ss.Name))
			}
			if err := r.Client.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
		return nil
	}
	key := client.ObjectKey{Namespace: ss.Namespace, Name: sandboxserver.NATSSecretName(ss.Name)}
	if err := r.Client.Get(ctx, key, &corev1.Secret{}); apierrors.IsNotFound(err) {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace,
			Labels: map[string]string{sandboxserver.LabelNATS: ss.Name}}, Data: map[string][]byte{}}
		for _, k := range sandboxserver.NATSPasswordKeys {
			raw := make([]byte, 24)
			if _, err := rand.Read(raw); err != nil {
				return err
			}
			secret.Data[k] = []byte(base64.RawURLEncoding.EncodeToString(raw))
		}
		if err := controllerutil.SetControllerReference(ss, secret, r.Client.Scheme()); err != nil {
			return err
		}
		if err := r.Client.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	} else if err != nil {
		return err
	}
	for _, obj := range []client.Object{nats.Config, nats.NetworkPolicy, nats.Service, nats.Deployment} {
		if err := r.Applier.Apply(ctx, obj, ss); err != nil {
			return fmt.Errorf("applying %s %s: %w", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName(), err)
		}
	}
	return nil
}

// ensureToken mints the token the server presents to its sandboxes' daemons, once.
func (r *SandboxServiceReconciler) ensureToken(ctx context.Context, ss *platformv1beta1.SandboxService) error {
	key := client.ObjectKey{Namespace: ss.Namespace, Name: sandboxserver.TokenSecretName(ss.Name)}
	if err := r.Client.Get(ctx, key, &corev1.Secret{}); err == nil || !apierrors.IsNotFound(err) {
		return err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace,
		Labels: map[string]string{sandboxserver.LabelServer: ss.Name}},
		Data: map[string][]byte{sandboxserver.TokenKey: []byte(base64.RawURLEncoding.EncodeToString(raw))}}
	if err := controllerutil.SetControllerReference(ss, secret, r.Client.Scheme()); err != nil {
		return err
	}
	if err := r.Client.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

// reconcileRoute applies an exposed service's Gateway route, and removes one it no longer needs.
func (r *SandboxServiceReconciler) reconcileRoute(ctx context.Context, ss *platformv1beta1.SandboxService, route *unstructured.Unstructured) error {
	if route != nil {
		return r.Applier.Apply(ctx, route, ss)
	}
	old := &unstructured.Unstructured{}
	old.SetGroupVersionKind(gateway.HTTPRouteGVK)
	old.SetNamespace(ss.Namespace)
	old.SetName(sandboxserver.ServerName(ss.Name))
	if err := r.Client.Delete(ctx, old); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return err
	}
	return nil
}

// refuseRoot says why a Native service's Root sandboxes cannot run here ("" when they can): only
// on a Sandboxed runtime (root on the host's kernel is root on the node's), and not where the
// cluster assigns user IDs (OpenShift's restricted SCCs refuse user 0).
func (r *SandboxServiceReconciler) refuseRoot(ss *platformv1beta1.SandboxService, class *platformv1beta1.SandboxClass) string {
	if ss.Spec.Native == nil || ss.Spec.Native.User != platformv1beta1.SandboxUserRoot {
		return ""
	}
	switch {
	case r.AssignedIDs:
		return "native.user Root: this cluster assigns pods' user IDs (OpenShift), and its restricted SCCs refuse user 0"
	case class != nil && class.Spec.Isolation == platformv1beta1.SandboxIsolationHostKernel:
		return fmt.Sprintf("native.user Root: SandboxClass %s shares the host kernel, where root in the sandbox is root on the node", class.Name)
	case class == nil && (ss.Spec.Runtime == "" || ss.Spec.Runtime == "runc"):
		return "native.user Root: runtime runc shares the host kernel, where root in the sandbox is root on the node"
	}
	return ""
}

// refuseDocker says why a Native service's Docker sandboxes cannot run here ("" when they can):
// they run privileged, which is contained only by a VM per pod, so they need root and a Kata
// RuntimeClass (kata-deploy and OpenShift sandboxed containers give a privileged container the
// guest's devices, not the node's). Substrate and external classes run no pods of the service's.
func (r *SandboxServiceReconciler) refuseDocker(ctx context.Context, ss *platformv1beta1.SandboxService, o sandboxserver.Options) (string, error) {
	if ss.Spec.Native == nil || !ss.Spec.Native.Docker {
		return "", nil
	}
	if ss.Spec.Native.User != platformv1beta1.SandboxUserRoot {
		return "native.docker: a Docker daemon runs as root; set native.user Root", nil
	}
	if o.Substrate != nil || o.External != nil {
		return "native.docker: runs only on an agent-sandbox class or runtime, whose sandboxes are pods under a Kata RuntimeClass", nil
	}
	name := o.RuntimeClass(ss.Spec.Runtime)
	if name == nil {
		return "native.docker: runtime runc shares the host kernel; Docker sandboxes need a Kata RuntimeClass", nil
	}
	rc := &nodev1.RuntimeClass{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: *name}, rc); err != nil {
		if apierrors.IsNotFound(err) {
			return "native.docker: RuntimeClass " + *name + " not found", nil
		}
		return "", err
	}
	if !strings.HasPrefix(rc.Handler, "kata") {
		return fmt.Sprintf("native.docker: RuntimeClass %s runs handler %s, not Kata: a privileged container is contained only by a VM per pod", rc.Name, rc.Handler), nil
	}
	return "", nil
}

// active counts the service's sandboxes.
func (r *SandboxServiceReconciler) active(ctx context.Context, ss *platformv1beta1.SandboxService) (int32, error) {
	if sub, err := onSubstrate(ctx, r.Client, ss); err != nil {
		return 0, err
	} else if sub {
		if r.Substrate == nil {
			return 0, nil
		}
		return r.substrateActive(ctx, ss)
	}
	if gvk, ok, err := externalSandboxKind(ctx, r.Client, r.Mapper, ss); err != nil {
		return 0, err
	} else if ok {
		items, err := externalSandboxes(ctx, r.Client, gvk, ss)
		return int32(len(items)), client.IgnoreNotFound(err)
	}
	if ss.Spec.Flavor == platformv1beta1.SandboxServiceFlavorNative {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(sandbox.SandboxGVK.GroupVersion().WithKind("SandboxList"))
		if err := r.Client.List(ctx, list, client.InNamespace(ss.Namespace),
			client.MatchingLabels{sandboxserver.LabelNativeSandbox: ss.Name}); err != nil {
			return 0, client.IgnoreNotFound(err)
		}
		return int32(len(list.Items)), nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(sandbox.SandboxClaimGVK.GroupVersion().WithKind("SandboxClaimList"))
	if err := r.Client.List(ctx, list, client.InNamespace(ss.Namespace),
		client.MatchingLabels{sandboxserver.LabelSandboxService: ss.Name}); err != nil {
		return 0, client.IgnoreNotFound(err)
	}
	return int32(len(list.Items)), nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *SandboxServiceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.SandboxService{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&rbacv1.Role{}).
		Owns(&rbacv1.RoleBinding{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Named("sandboxservice").
		Complete(r)
}
