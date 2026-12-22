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
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/intutic/agent-idp/pkg/sandboxclass"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=platforminventories,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=platforminventories/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch

// inventoryEvery is how often the inventory is retaken: upstreams change outside this operator.
const inventoryEvery = 5 * time.Minute

// inventoryComponent is an upstream: the API the platform uses from it (none for one that serves
// no Kubernetes API), and where bootstrap
// (hack/kind/bootstrap.sh) installs its controller.
type inventoryComponent struct {
	name                string
	gvk                 schema.GroupVersionKind
	namespace, workload string
}

// inventoryComponents are the upstreams the platform integrates with, in bootstrap's order, then
// those it runs beside.
var inventoryComponents = []inventoryComponent{
	{"cert-manager", schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}, "cert-manager", "cert-manager"},
	{"kagent", schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentTemplate"}, "kagent", "kagent-controller"},
	{"agent-substrate", schema.GroupVersionKind{Group: "ate.dev", Version: "v1", Kind: "WorkerPool"}, "ate-system", "ate-api-server"},
	{"agent-sandbox", schema.GroupVersionKind{Group: "agents.x-k8s.io", Version: "v1beta1", Kind: "Sandbox"}, "agent-sandbox-system", "agent-sandbox-controller"},
	{"agentgateway", schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "Gateway"}, "agentgateway-system", "agentgateway"},
	{"volcano", schema.GroupVersionKind{Group: "scheduling.volcano.sh", Version: "v1beta1", Kind: "PodGroup"}, "volcano-system", "volcano-scheduler"},
	{"kuberay", schema.GroupVersionKind{Group: "ray.io", Version: "v1", Kind: "RayService"}, "kuberay-system", "kuberay-operator"},
	{"argo-workflows", schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Workflow"}, "argo", "workflow-controller"},
	{"argo-events", schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Sensor"}, "argo-events", "controller-manager"},
	{"kyverno", schema.GroupVersionKind{Group: "kyverno.io", Version: "v1", Kind: "ClusterPolicy"}, "kyverno", "kyverno-admission-controller"},
	{"kueue", schema.GroupVersionKind{Group: "kueue.x-k8s.io", Version: "v1beta2", Kind: "ClusterQueue"}, "kueue-system", "kueue-controller-manager"},
	{"external-secrets", schema.GroupVersionKind{Group: "external-secrets.io", Version: "v1", Kind: "ExternalSecret"}, "external-secrets", "external-secrets"},
	{"open-cluster-management", schema.GroupVersionKind{Group: "cluster.open-cluster-management.io", Version: "v1", Kind: "ManagedCluster"},
		"open-cluster-management", "cluster-manager"},
	// Installed by bootstrap only with WITH_AIBRIX=1 (hack/kind/install-aibrix.sh): its ModelAdapter
	// controller; its PodAutoscaler controller runs beside it, aibrix-autoscaling-controller-manager.
	{"aibrix", schema.GroupVersionKind{Group: "model.aibrix.ai", Version: "v1alpha1", Kind: "ModelAdapter"}, "aibrix-system", "aibrix-lora-controller-manager"},
	// Installed by bootstrap only with WITH_KUBEVIRT=1 (hack/kind/install-kubevirt.sh), for the KubeVirt
	// sandbox provider, which status.providers lists per class.
	{"kubevirt", schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstance"}, "kubevirt", "virt-operator"},
	// Installed by bootstrap only with WITH_KAI=1 (hack/kind/install-kai.sh): its scheduler, which
	// KAI's operator runs as the default shard's Deployment.
	{"kai-scheduler", schema.GroupVersionKind{Group: "scheduling.run.ai", Version: "v2", Kind: "Queue"}, "kai-scheduler", "kai-scheduler-default"},
	// Installed on a GPU lane (hack/serving/install-nim-operator.sh), for a nim ServingClass: its
	// controller, as its Helm chart names it for release nim-operator.
	{"nim-operator", schema.GroupVersionKind{Group: "apps.nvidia.com", Version: "v1alpha1", Kind: "NIMService"}, "nim-operator", "nim-operator-k8s-nim-operator"},
	// Installed by bootstrap only with WITH_KFP=1 (hack/kind/install-kfp.sh): its API server.
	{"kubeflow-pipelines", schema.GroupVersionKind{Group: "kubeflow.org", Version: "v1beta1", Kind: "ScheduledWorkflow"}, "kubeflow", "ml-pipeline"},
	// Not installed by bootstrap: reported so an Open Data Hub the platform runs beside is visible
	// (its operator as OLM installs it, in openshift-operators).
	{"open-data-hub", schema.GroupVersionKind{Group: "datasciencecluster.opendatahub.io", Version: "v3", Kind: "DataScienceCluster"},
		"openshift-operators", "opendatahub-operator-controller-manager"},
	// The efficiency reports' cost sources, which serve no Kubernetes API. OpenCost is installed by
	// bootstrap only with WITH_OPENCOST=1 (hack/kind/install-opencost.sh); Kubecost never is: its
	// frontend, which its API is reached through, as its 3.x Helm chart names it for release kubecost.
	{"opencost", schema.GroupVersionKind{}, "opencost", "opencost"},
	{"kubecost", schema.GroupVersionKind{}, "kubecost", "kubecost-frontend"},
}

// inventoryElsewhere is where an upstream's controller runs when an operator other than bootstrap
// installed it and bootstrap's location has none: Red Hat's Kueue operator, behind Open Data
// Hub's Kueue "Unmanaged", runs Kueue in its own namespace.
var inventoryElsewhere = map[string]client.ObjectKey{
	"kueue": {Namespace: "openshift-kueue-operator", Name: "kueue-controller-manager"},
}

// PlatformInventoryReconciler keeps the inventory ("cluster") of the upstreams this platform
// integrates with: whether each one's API is served, and whether its controller is Available. With
// AcceleratorInventory it lists the cluster's GPUs too.
type PlatformInventoryReconciler struct {
	Client client.Client
	// Mapper answers which APIs the cluster serves (it rediscovers on a miss).
	Mapper meta.RESTMapper
	// Reader reads past the cache, for AcceleratorInventory.
	Reader               client.Reader
	AcceleratorInventory bool
}

func (r *PlatformInventoryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	inv := &platformv1beta1.PlatformInventory{}
	if err := r.Client.Get(ctx, req.NamespacedName, inv); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	components := make([]platformv1beta1.InventoryComponent, 0, len(inventoryComponents))
	for _, c := range inventoryComponents {
		got, err := r.observe(ctx, c)
		if err != nil {
			return ctrl.Result{}, err
		}
		components = append(components, got)
	}
	providers, err := r.providers(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	var accelerators []platformv1beta1.InventoryAccelerator
	if r.AcceleratorInventory {
		if accelerators, err = r.accelerators(ctx); err != nil {
			return ctrl.Result{}, err
		}
	}
	if !equality.Semantic.DeepEqual(inv.Status.Components, components) || !equality.Semantic.DeepEqual(inv.Status.Providers, providers) ||
		!equality.Semantic.DeepEqual(inv.Status.Accelerators, accelerators) {
		inv.Status.Components, inv.Status.Providers, inv.Status.Accelerators = components, providers, accelerators
		inv.Status.ObservedTime = &metav1.Time{Time: time.Now()}
		if err := r.Client.Status().Update(ctx, inv); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	return ctrl.Result{RequeueAfter: inventoryEvery}, nil
}

// providers are the out-of-tree sandbox providers: one per external SandboxClass, named for the
// class, with its sandbox kind and the controller its CRD names.
func (r *PlatformInventoryReconciler) providers(ctx context.Context) ([]platformv1beta1.InventoryComponent, error) {
	var classes platformv1beta1.SandboxClassList
	if err := r.Client.List(ctx, &classes); err != nil {
		return nil, err
	}
	var out []platformv1beta1.InventoryComponent
	for _, class := range classes.Items {
		ext := class.Spec.External
		if class.Spec.Provider != platformv1beta1.SandboxProviderExternal || ext == nil {
			continue
		}
		kinds, problem, err := sandboxclass.ResolveExternal(ctx, r.Client, r.Mapper, ext)
		if err != nil {
			return nil, err
		}
		if problem != nil {
			out = append(out, platformv1beta1.InventoryComponent{Name: class.Name,
				API: ext.TemplateRef.APIGroup + ", " + strings.TrimSuffix(ext.TemplateRef.Kind, "Template")})
			continue
		}
		got, err := r.observe(ctx, inventoryComponent{name: class.Name, gvk: kinds.Sandbox,
			namespace: kinds.Controller.Namespace, workload: kinds.Controller.Name})
		if err != nil {
			return nil, err
		}
		out = append(out, got)
	}
	return out, nil
}

func (r *PlatformInventoryReconciler) observe(ctx context.Context, c inventoryComponent) (platformv1beta1.InventoryComponent, error) {
	got := platformv1beta1.InventoryComponent{Name: c.name, Controller: c.namespace + "/" + c.workload}
	if !c.gvk.Empty() {
		got.API = c.gvk.GroupVersion().String() + ", " + c.gvk.Kind
		_, err := r.Mapper.RESTMapping(c.gvk.GroupKind(), c.gvk.Version)
		switch {
		case err == nil:
			got.APIServed = true
		case !meta.IsNoMatchError(err):
			return got, err
		}
	}
	dep := &appsv1.Deployment{}
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: c.namespace, Name: c.workload}, dep)
	if alt, ok := inventoryElsewhere[c.name]; ok && apierrors.IsNotFound(err) {
		if err = r.Client.Get(ctx, alt, dep); err == nil {
			got.Controller = alt.String()
		}
	}
	if err != nil {
		return got, client.IgnoreNotFound(err)
	}
	for _, cond := range dep.Status.Conditions {
		if cond.Type == appsv1.DeploymentAvailable && cond.Status == "True" {
			got.Ready = true
		}
	}
	if cs := dep.Spec.Template.Spec.Containers; len(cs) > 0 {
		got.Version = imageTag(cs[0].Image)
	}
	return got, nil
}

// imageTag is an image reference's tag ("" when it has none), its digest set aside.
func imageTag(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndexByte(image, ':'); i > strings.LastIndexByte(image, '/') {
		return image[i+1:]
	}
	return ""
}

// SetupWithManager sets up the controller with the Manager.
func (r *PlatformInventoryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// status.providers lists the external SandboxClasses: a class added or removed shows at once,
	// not at the next resync.
	toCluster := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: "cluster"}}}
	})
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.PlatformInventory{}).
		Watches(&platformv1beta1.SandboxClass{}, toCluster).
		Named("platforminventory").
		Complete(r)
}
