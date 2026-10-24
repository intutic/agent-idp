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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/netpolicy"
	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/sandboxserver"
)

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=sandboxservices,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=sandboxservices/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods/exec,verbs=create;get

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
	// APIServerEgress lets the server through a default-deny to the API server.
	APIServerEgress netpolicy.APIServerEgress
}

func (r *SandboxServiceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ss := &platformv1beta1.SandboxService{}
	if err := r.Client.Get(ctx, req.NamespacedName, ss); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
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
	ss.Status.URL = ""
	if ready {
		ss.Status.URL = sandboxserver.URL(ss)
	}
	if !equality.Semantic.DeepEqual(before, &ss.Status) {
		if err := r.Client.Status().Update(ctx, ss); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	return ctrl.Result{RequeueAfter: sandboxServiceResync}, nil
}

func (r *SandboxServiceReconciler) render(ctx context.Context, ss *platformv1beta1.SandboxService) (bool, string, string, error) {
	if r.Image == "" {
		return false, reasonSandboxServiceNotConfigured, "this operator runs without a sandbox server image (SANDBOX_SERVER_IMAGE)", nil
	}
	objs, err := sandboxserver.Build(ss, r.Image)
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
		if err := r.Applier.Apply(ctx, obj, ss); err != nil {
			return false, "", "", fmt.Errorf("applying %s %s: %w", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName(), err)
		}
	}
	live := &appsv1.Deployment{}
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(objs.Deployment), live); err != nil {
		return false, "", "", client.IgnoreNotFound(err)
	}
	if live.Status.ObservedGeneration < live.Generation || live.Status.UpdatedReplicas < 1 || live.Status.AvailableReplicas < 1 {
		return false, reasonSandboxServiceStarting, "sandbox server " + live.Name + " is not available yet", nil
	}
	return true, reasonSandboxServiceServing, "", nil
}

// active counts the service's sandboxes.
func (r *SandboxServiceReconciler) active(ctx context.Context, ss *platformv1beta1.SandboxService) (int32, error) {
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
