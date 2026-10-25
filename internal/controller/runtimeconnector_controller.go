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
	"encoding/json"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/connector"
	"github.com/intutic/agent-idp/pkg/gateway"
	"github.com/intutic/agent-idp/pkg/netpolicy"
)

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=runtimeconnectors,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=runtimeconnectors/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=agentsessions,verbs=get
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cilium.io,resources=ciliumnetworkpolicies,verbs=get;list;watch;create;update;patch;delete

// runtimeConnectorResync re-reads what a connector depends on that no watch covers: its
// credential Secret (a rotation restarts the connector).
const runtimeConnectorResync = 5 * time.Minute

// Ready reasons on a RuntimeConnector.
const (
	reasonConnectorNotConfigured   = "NotConfigured"
	reasonConnectorAgentNotFound   = "AgentNotFound"
	reasonConnectorAgentNotReady   = "AgentNotReady"
	reasonConnectorAgentUnsuitable = "AgentUnsuitable"
	reasonConnectorNoCredentials   = "CredentialsNotFound"
	reasonConnectorStarting        = "Starting"
	reasonConnectorRunning         = "Running"
	reasonConnectorInvalidEndpoint = "InvalidEndpoint"
)

// RuntimeConnectorReconciler runs each RuntimeConnector as a Deployment of cmd/connector, with
// the identity, permissions and network reach its product protocol needs and no more.
type RuntimeConnectorReconciler struct {
	Client  client.Client
	Applier *Applier
	// Image is cmd/connector's image (CONNECTOR_IMAGE); empty renders nothing and says so.
	Image string
	// GatewayName and GatewayNamespace locate the shared Gateway the connector calls agents
	// through; GatewayAudience is its token audience.
	GatewayName, GatewayNamespace, GatewayAudience string
	// APIServerEgress lets the connector through a default-deny to the API server.
	APIServerEgress netpolicy.APIServerEgress
}

// connectorModel is the model a runtime's usage is reported under: the agent's model, else its
// pool, else its provider.
func connectorModel(ma *platformv1beta1.ManagedAgent) string {
	switch m := ma.Spec.Model; {
	case m.Model != "":
		return m.Model
	case m.ModelPoolRef != "":
		return m.ModelPoolRef
	case m.Provider != "":
		return m.Provider
	}
	return "default"
}

func (r *RuntimeConnectorReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	rc := &platformv1beta1.RuntimeConnector{}
	if err := r.Client.Get(ctx, req.NamespacedName, rc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	ready, reason, msg, err := r.render(ctx, rc)
	if err != nil {
		return ctrl.Result{}, err
	}
	st := metav1.ConditionFalse
	if ready {
		st = metav1.ConditionTrue
	}
	if err := r.writeStatus(ctx, rc, st, reason, msg); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: runtimeConnectorResync}, nil
}

// render applies everything the connector runs as, and answers whether it is ready and, if not,
// why.
func (r *RuntimeConnectorReconciler) render(ctx context.Context, rc *platformv1beta1.RuntimeConnector) (bool, string, string, error) {
	if r.Image == "" {
		return false, reasonConnectorNotConfigured, "this operator runs without a connector image (CONNECTOR_IMAGE)", nil
	}
	if r.GatewayName == "" {
		return false, reasonConnectorNotConfigured, "a connector calls agents through the shared Gateway, and this operator runs without one (agentgateway.enabled)", nil
	}
	type runtimeConfig struct {
		Name     string `json:"name"`
		Agent    string `json:"agent"`
		Endpoint string `json:"endpoint"`
		Model    string `json:"model"`
	}
	runtimes := make([]runtimeConfig, 0, len(rc.Spec.Runtimes))
	for _, rt := range rc.Spec.Runtimes {
		ma := &platformv1beta1.ManagedAgent{}
		if err := r.Client.Get(ctx, client.ObjectKey{Namespace: rc.Namespace, Name: rt.AgentRef}, ma); err != nil {
			if apierrors.IsNotFound(err) {
				return false, reasonConnectorAgentNotFound, fmt.Sprintf("runtime %q: ManagedAgent %s not found", rt.Name, rt.AgentRef), nil
			}
			return false, "", "", err
		}
		if problem, err := connector.AgentProblem(ctx, r.Client, ma); err != nil {
			return false, "", "", err
		} else if problem != "" {
			return false, reasonConnectorAgentUnsuitable, fmt.Sprintf("runtime %q: %s", rt.Name, problem), nil
		}
		if ma.Status.Endpoint == "" {
			return false, reasonConnectorAgentNotReady, fmt.Sprintf("runtime %q: ManagedAgent %s has no endpoint yet", rt.Name, rt.AgentRef), nil
		}
		runtimes = append(runtimes, runtimeConfig{Name: rt.Name, Agent: rt.AgentRef, Endpoint: ma.Status.Endpoint, Model: connectorModel(ma)})
	}
	secret := &corev1.Secret{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: rc.Namespace, Name: rc.Spec.CredentialsSecretRef}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return false, reasonConnectorNoCredentials, "Secret " + rc.Spec.CredentialsSecretRef + " not found", nil
		}
		return false, "", "", err
	}
	if len(secret.Data[platformv1beta1.RuntimeConnectorCredentialKey]) == 0 {
		return false, reasonConnectorNoCredentials, fmt.Sprintf("Secret %s has no %q key", secret.Name, platformv1beta1.RuntimeConnectorCredentialKey), nil
	}
	concurrency := rc.Spec.Concurrency
	if concurrency == 0 {
		concurrency = 4
	}
	cfg, err := json.Marshal(map[string]any{
		"type": rc.Spec.Type, "namespace": rc.Namespace, "name": rc.Name, "endpoint": rc.Spec.Endpoint,
		"workspaceID": rc.Spec.WorkspaceID, "daemonID": string(rc.UID), "runtimes": runtimes, "concurrency": concurrency,
		"allowRemoteMCP": rc.Spec.AllowRemoteMCP,
	})
	if err != nil {
		return false, "", "", err
	}
	objs, err := connector.Build(rc, connector.Options{
		Image: r.Image, Config: string(cfg), CredentialsVersion: secret.ResourceVersion,
		GatewayNamespace: r.GatewayNamespace, GatewayPodLabels: map[string]string{gateway.PodLabelGatewayName: r.GatewayName},
		GatewayAudience: r.GatewayAudience,
	})
	if err != nil {
		return false, reasonConnectorInvalidEndpoint, err.Error(), nil
	}
	apiServer, err := r.APIServerEgress.Build(rc.Namespace, connector.Name(rc.Name)+"-apiserver", connector.PodLabels(rc.Name))
	if err != nil {
		return false, "", "", err
	}
	dep := objs.Deployment
	for _, obj := range []client.Object{objs.ServiceAccount, objs.Role, objs.RoleBinding, objs.NetworkPolicy, apiServer, dep} {
		if err := r.Applier.Apply(ctx, obj, rc); err != nil {
			return false, "", "", fmt.Errorf("applying %s %s: %w", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName(), err)
		}
	}
	live := &appsv1.Deployment{}
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(dep), live); err != nil {
		return false, "", "", client.IgnoreNotFound(err)
	}
	if live.Status.ObservedGeneration < live.Generation || live.Status.UpdatedReplicas < 1 || live.Status.AvailableReplicas < 1 {
		return false, reasonConnectorStarting, "connector " + dep.Name + " is not available yet", nil
	}
	return true, reasonConnectorRunning, "", nil
}

// writeStatus applies the operator's part of the status (observedGeneration, Ready) under its
// own field manager, leaving the connector's part (pkg/connector.FieldManager) alone.
func (r *RuntimeConnectorReconciler) writeStatus(ctx context.Context, rc *platformv1beta1.RuntimeConnector, st metav1.ConditionStatus, reason, msg string) error {
	since := metav1.Now()
	for _, c := range rc.Status.Conditions {
		if c.Type == "Ready" && c.Status == st {
			if c.Reason == reason && c.Message == msg && rc.Status.ObservedGeneration == rc.Generation {
				return nil // nothing to write
			}
			since = c.LastTransitionTime
		}
	}
	u := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
		"observedGeneration": rc.Generation,
		"conditions": []any{map[string]any{"type": "Ready", "status": string(st), "reason": reason, "message": msg,
			"observedGeneration": rc.Generation, "lastTransitionTime": since.UTC().Format(time.RFC3339)}},
	}}}
	u.SetAPIVersion(platformv1beta1.SchemeGroupVersion.String())
	u.SetKind("RuntimeConnector")
	u.SetNamespace(rc.Namespace)
	u.SetName(rc.Name)
	//nolint:staticcheck // client.Apply on unstructured: see ssa.go.
	return client.IgnoreNotFound(r.Client.Status().Patch(ctx, u, client.Apply, client.FieldOwner(platformv1beta1.FieldManager), client.ForceOwnership))
}

// connectorsOf maps a ManagedAgent to the RuntimeConnectors in its namespace that run it.
func (r *RuntimeConnectorReconciler) connectorsOf(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &platformv1beta1.RuntimeConnectorList{}
	if err := r.Client.List(ctx, list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var out []reconcile.Request
	for _, rc := range list.Items {
		for _, rt := range rc.Spec.Runtimes {
			if rt.AgentRef == obj.GetName() {
				out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&rc)})
				break
			}
		}
	}
	return out
}

// SetupWithManager sets up the controller with the Manager.
func (r *RuntimeConnectorReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.RuntimeConnector{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&rbacv1.Role{}).
		Owns(&rbacv1.RoleBinding{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Watches(&platformv1beta1.ManagedAgent{}, handler.EnqueueRequestsFromMapFunc(r.connectorsOf)).
		Named("runtimeconnector").
		Complete(r)
}
