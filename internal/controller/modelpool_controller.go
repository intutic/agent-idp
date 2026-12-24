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
	"cmp"
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/backends/hardware"
	"github.com/intutic/agent-idp/pkg/backends/modelsync"
	"github.com/intutic/agent-idp/pkg/backends/ollamastandalone"
	"github.com/intutic/agent-idp/pkg/backends/sglangstandalone"
	"github.com/intutic/agent-idp/pkg/backends/vllmstandalone"
	"github.com/intutic/agent-idp/pkg/kai"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/netpolicy"
	"github.com/intutic/agent-idp/pkg/ray"
)

// poolUpstreamAPIKey is the credential the router presents to a self-hosted pool. None of the
// engines authenticate (the pool is reachable only from inside the cluster, and the router
// is the only caller its NetworkPolicy will admit once Slice F narrows it), but LiteLLM's
// openai provider insists on a non-empty key.
const poolUpstreamAPIKey = "not-needed"

// servingModeStandalone is ModelPoolServing.Mode's non-default enum value (the CRD default
// and every other valid value, per its own kubebuilder Enum marker, is RayService — the
// production path Reconcile falls through to).
const servingModeStandalone = "Standalone"

// modelPoolRequeueInterval is how often an in-flight (not-yet-Ready) backend is re-polled.
// This reconciler has no watch on the RayService/Deployment it owns (see reconcileRayService/
// reconcileStandalone's doc for the real bug found live that this fixes), so re-checking
// status is entirely this poll loop's job — 15s, not modelArtifactRequeueInterval's 5s: a
// real model download+load routinely takes minutes, so polling that fast just adds load
// without changing how quickly the pool actually goes Ready.
const modelPoolRequeueInterval = 15 * time.Second

// defaultRayVersion/defaultRayServeImage/defaultVLLMStandaloneImage are used when the
// corresponding ModelPoolReconciler field is empty — the same optional-override-with-
// sane-default pattern as SandboxReconciler.GuardianImage.
const (
	defaultRayVersion    = "2.56.0"
	defaultRayServeImage = "rayproject/ray:2.56.0"
	// MUST stay a multi-arch tag. vLLM publishes latest-arm64 / latest-x86_64 alongside the
	// multi-arch latest and vX.Y.Z, and this default was pinned to the arm64-only tag —
	// convenient on an Apple Silicon laptop, unpullable on every amd64 cluster, which is
	// essentially every real one. It went unseen because M8's vLLM spec only ever ran on that
	// laptop. Check `docker manifest inspect` lists amd64 before changing this.
	//
	// v0.29.0's amd64 half was verified live on a GKE e2-standard-4 node (2026-09-20): this
	// exact Deployment shape reached Ready in 9m11s and returned real generated tokens
	// ("Hello! How can I help you today?", 10 completion tokens, fingerprint
	// vllm-0.29.0-f3ed6017). Note the first request is what triggers vLLM's CPU compilation,
	// so it blocks for minutes AFTER /health already reports 200 — a 180s client timeout was
	// not enough on 2 vCPUs, which matters for anything that probes this path.
	defaultVLLMStandaloneImage = "vllm/vllm-openai-cpu:v0.31.0"
	// The CUDA build (multi-arch; the arm64 half is CUDA for Grace, not a CPU build). SGLang
	// publishes its CPU engine as the separate, amd64-only -xeon tag — dev-values.yaml points
	// SGLANG_STANDALONE_IMAGE there for CPU clusters. Verified live on GKE g2-standard-4 + L4
	// (M8b lane, docs/lanes/live-gke-lanes.md); the kind lane on Apple silicon cannot run
	// either SGLang image, which is why M8's SGLang spec skips there.
	defaultSGLangStandaloneImage = "lmsysorg/sglang:v0.5.21"
	// Multi-arch (amd64 + arm64); verified on Apple silicon in the Slice 0 spike (0.34.4:
	// qwen2.5:0.5b pulled in 11 s, first answer in 2.0 s). Keep in step with OLLAMA_IMAGE in
	// hack/versions.env.
	defaultOllamaStandaloneImage = "ollama/ollama:0.40.2"
	// The S3 client (rclone, MIT) the model-sync init container runs; the chart's
	// objectStore.clientImage.
	defaultStoreClientImage = "docker.io/rclone/rclone:1.75.2"
	// The object store credentials Secret the chart renders for its development MinIO
	// (templates/minio/minio.yaml); a bring-your-own store names its own (objectStore.credentialsSecret).
	defaultModelStoreSecret = "agentidp-object-store"
	// The chart's default objectStore.bucket.
	defaultObjectStoreBucket = "models"
)

// ModelPoolReconciler reconciles a ModelPool object: gates on its referenced
// ModelArtifact being Verified and LicenseApproved, then builds either a RayService
// (production; pkg/ray) or a Standalone Deployment+Service running the pool's engine —
// vLLM (pkg/backends/vllmstandalone), SGLang (pkg/backends/sglangstandalone) or Ollama
// (pkg/backends/ollamastandalone; the real-token path a kind cluster gates on) — per
// spec.serving.mode/engine, surfacing ArtifactReady and Serving. Once Serving, the pool is
// registered in the platform's model router (LiteLLM) under litellm.PoolModelName, recorded
// as status.liteLLMModelName with RouterRegistered — the name a ManagedAgent pinned to the
// pool requests (internal/controller/model_target.go).
type ModelPoolReconciler struct {
	client.Client
	Scheme  *runtime.Scheme
	Applier *Applier

	// LiteLLM registers Serving pools as router deployments. Nil (LiteLLM disabled) reports
	// RouterRegistered=False/RouterDisabled and leaves agents to reach servingEndpoint directly.
	LiteLLM *litellm.Client

	// RayServeImage/RayVersion/VLLMStandaloneImage/SGLangStandaloneImage/OllamaStandaloneImage
	// override the built-in defaults. Empty uses the matching default* constant above.
	RayServeImage         string
	RayVersion            string
	VLLMStandaloneImage   string
	SGLangStandaloneImage string
	OllamaStandaloneImage string
	// GPUAllocation is how pools get GPUs: "" (the device plugin's nvidia.com/gpu) or
	// hardware.AllocationDRA (a ResourceClaim of NVIDIA's DRA driver).
	GPUAllocation string
	// AssignedIDs is true where the cluster assigns pods' user and fsGroup (OpenShift).
	AssignedIDs bool

	// PrometheusAddress is the Prometheus a QueueDepth pool's KEDA ScaledObject queries, and
	// PrometheusNamespace where it runs, which the pool's NetworkPolicy lets scrape the engine.
	PrometheusAddress   string
	PrometheusNamespace string
	// EfficiencyEnabled lets that Prometheus scrape every pool, for the efficiency reports.
	EfficiencyEnabled bool

	// SystemNamespace is where the model router (LiteLLM) and, in development, the model store
	// (MinIO) run —
	// the one caller each pool's NetworkPolicy admits on its serving port, and where the store
	// credentials are read from. Empty falls back to the chart's default namespace.
	SystemNamespace string

	// The object store model artifacts live in (the chart's objectStore): StoreClientImage the
	// S3 client the model-sync init container runs; ModelStoreEndpoint its S3 endpoint (empty =
	// AWS S3); ModelStoreRegion its region (empty = us-east-1); ModelStoreSecret the credentials
	// Secret in SystemNamespace (empty = the chart's development MinIO's), copied into each
	// pool's namespace as modelsync.CredentialsSecretName.
	StoreClientImage   string
	ModelStoreEndpoint string
	ModelStoreRegion   string
	ModelStoreSecret   string
	// ModelStoreBucket is the store's bucket (empty = "models"); a pool's LoRA registry lives
	// under loras/ in it.
	ModelStoreBucket string
	// ModelStoreProvider is the kind of S3 store, as rclone names it (the chart's
	// objectStore.provider, resolved); empty lets the sync infer it.
	ModelStoreProvider string

	// VolcanoQueue names the Volcano Queue every RayService this reconciler builds gets
	// gang-scheduled through (M12e). Empty when Volcano isn't enabled — see
	// ray.Options.VolcanoQueue's doc.
	VolcanoQueue string

	// ServingScheduler is "kai" when serving pods go to KAI Scheduler (M66): Standalone pods get
	// its scheduler name, and pods and RayServices its queue label (the pool's tenant's queue, else
	// KAIDefaultQueue). Empty leaves Standalone pods on the default scheduler and Ray pools on
	// VolcanoQueue.
	ServingScheduler string
	KAIDefaultQueue  string
	// KAIGPUSharingMode is KAI's global.gpuSharingMode as installed (the chart's kai.gpuSharingMode):
	// HamiCore caps a shared pod's GPU memory at its share, and a NIM pool may then take a share.
	KAIGPUSharingMode string

	// GatewayName/GatewayNamespace locate the shared Gateway a pool in routing mode InferencePool
	// is reached through; empty GatewayName refuses that mode (GatewayNotConfigured).
	GatewayName      string
	GatewayNamespace string
	// EndpointPickerImage overrides llm-d's endpoint picker image (defaultEndpointPickerImage).
	EndpointPickerImage string
	// PDSidecarImage is llm-d's routing sidecar a disaggregated pool's decode replicas run;
	// empty is the pinned llm-d-router release's.
	PDSidecarImage string
	// APIServerEgress lets a pool's endpoint picker reach the API server through its namespace's
	// default-deny (the chart's networkPolicy.apiServerEgress).
	APIServerEgress netpolicy.APIServerEgress
	// AIBrixRuntimeImage is AIBrix's runtime sidecar for pools on an aibrix class that serve
	// adapters; empty is defaultAIBrixRuntimeImage. AIBrixNamespace is where AIBrix's controllers
	// run (they call a pool's runtime sidecar and scrape its metrics); empty is aibrix-system.
	AIBrixRuntimeImage, AIBrixNamespace string
	// KubeRayNamespace is where the KubeRay operator runs (it configures a RayService pool through
	// the head's dashboard and checks its Serve proxy); empty is kuberay-system.
	KubeRayNamespace string
	// KEDAHTTPNamespace is where the KEDA HTTP add-on runs. Standalone pools without a floor then
	// scale to zero; empty keeps a replica of each.
	KEDAHTTPNamespace string
}

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelpools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelpools/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelpools/finalizers,verbs=update
// +kubebuilder:rbac:groups=resource.k8s.io,resources=resourceclaimtemplates,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=modelartifacts,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=managedagents,verbs=list
// +kubebuilder:rbac:groups=ray.io,resources=rayservices,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=ray.io,resources=rayclusters,verbs=list;patch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch

func (r *ModelPoolReconciler) rayServeImage() string {
	if r.RayServeImage != "" {
		return r.RayServeImage
	}
	return defaultRayServeImage
}

func (r *ModelPoolReconciler) rayVersion() string {
	if r.RayVersion != "" {
		return r.RayVersion
	}
	return defaultRayVersion
}

func (r *ModelPoolReconciler) vllmStandaloneImage() string {
	if r.VLLMStandaloneImage != "" {
		return r.VLLMStandaloneImage
	}
	return defaultVLLMStandaloneImage
}

func (r *ModelPoolReconciler) sglangStandaloneImage() string {
	if r.SGLangStandaloneImage != "" {
		return r.SGLangStandaloneImage
	}
	return defaultSGLangStandaloneImage
}

func (r *ModelPoolReconciler) systemNamespace() string {
	if r.SystemNamespace != "" {
		return r.SystemNamespace
	}
	return defaultSystemNamespace
}

func (r *ModelPoolReconciler) modelStoreRegion() string {
	if r.ModelStoreRegion != "" {
		return r.ModelStoreRegion
	}
	return "us-east-1"
}

func (r *ModelPoolReconciler) storeClientImage() string {
	if r.StoreClientImage != "" {
		return r.StoreClientImage
	}
	return defaultStoreClientImage
}

// syncOptions are the platform-side inputs of a pool's model sync (pkg/backends/modelsync).
func (r *ModelPoolReconciler) syncOptions() modelsync.Options {
	return modelsync.Options{ClientImage: r.storeClientImage(), Endpoint: r.ModelStoreEndpoint, Region: r.modelStoreRegion(),
		Provider: r.ModelStoreProvider, AssignedIDs: r.AssignedIDs}
}

// ensureModelStoreSecret copies the model store's credentials into pool's namespace (owned by
// the pool) so its sync init container and Ray Serve LLM can read them — a Secret does not
// cross namespaces, and the pool lives wherever its tenant does.
func (r *ModelPoolReconciler) ensureModelStoreSecret(ctx context.Context, pool *platformv1beta1.ModelPool) error {
	name := r.ModelStoreSecret
	if name == "" {
		name = defaultModelStoreSecret
	}
	src := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: r.systemNamespace(), Name: name}, src); err != nil {
		return fmt.Errorf("reading object store credentials %s/%s (the chart's objectStore.credentialsSecret, or minio.enabled "+
			"for development): %w", r.systemNamespace(), name, err)
	}
	dst := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{Kind: "Secret", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: modelsync.CredentialsSecretName, Namespace: pool.Namespace},
		Type:       corev1.SecretTypeOpaque,
		Data:       src.Data,
	}
	if err := r.Applier.Apply(ctx, dst, pool); err != nil {
		return fmt.Errorf("applying model store credentials into %s: %w", pool.Namespace, err)
	}
	return nil
}

// ensureCachePVC applies the pool's cache PersistentVolumeClaim when spec.storage.cache asks
// for one. A claim's storageClassName and access modes are immutable; SSA re-applies the same
// values, and a size change grows the claim where the StorageClass allows expansion.
func (r *ModelPoolReconciler) ensureCachePVC(ctx context.Context, pool *platformv1beta1.ModelPool) error {
	if pool.Spec.Storage == nil || pool.Spec.Storage.Cache == nil {
		return nil
	}
	cache := pool.Spec.Storage.Cache
	mode := corev1.PersistentVolumeAccessMode(cache.AccessMode)
	if mode == "" {
		mode = corev1.ReadWriteOnce
	}
	pvc := &corev1.PersistentVolumeClaim{
		TypeMeta:   metav1.TypeMeta{Kind: "PersistentVolumeClaim", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: modelsync.PVCName(pool), Namespace: pool.Namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{mode},
			StorageClassName: cache.StorageClassName,
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: cache.Size}},
		},
	}
	if err := r.Applier.Apply(ctx, pvc, pool); err != nil {
		return fmt.Errorf("applying cache PersistentVolumeClaim: %w", err)
	}
	return nil
}

// applyPoolNetworkPolicy gives pool's serving pods the one NetworkPolicy they need to work
// under the platform's default deny: the router in, the model pull out (pkg/netpolicy).
func (r *ModelPoolReconciler) applyPoolNetworkPolicy(ctx context.Context, pool *platformv1beta1.ModelPool, servingPort int32, aibrix bool) error {
	var gatewayProxy map[string]string
	if usesInferencePool(pool) && r.GatewayName != "" {
		gatewayProxy = r.gatewayPodLabels()
	}
	scraper := ""
	if pool.Spec.Autoscaling.ScalesOnQueueDepth() || r.EfficiencyEnabled {
		scraper = r.prometheusNamespace()
	}
	onRay := pool.Spec.Serving.Mode != servingModeStandalone
	engineScraper := scraper
	if onRay {
		engineScraper = "" // a scrape of the Serve port is a request, which wakes an idle pool
	}
	np := netpolicy.BuildModelPoolNetworkPolicy(pool.Namespace, pool.Name, r.systemNamespace(), servingPort, gatewayProxy, engineScraper)
	if aibrix {
		// AIBrix's controllers load adapters through the runtime sidecar and read vLLM's metrics.
		ns := r.AIBrixNamespace
		if ns == "" {
			ns = "aibrix-system"
		}
		netpolicy.AdmitNamespace(np, ns, servingPort, 8080)
	}
	if r.scalesToZero(pool) {
		netpolicy.AdmitNamespace(np, r.KEDAHTTPNamespace, servingPort)
	}
	if onRay {
		netpolicy.AdmitNamespace(np, cmp.Or(r.KubeRayNamespace, "kuberay-system"), servingPort, ray.DashboardPort)
		if scraper != "" {
			netpolicy.AdmitNamespace(np, scraper, ray.MetricsPort)
		}
	}
	if err := r.Applier.Apply(ctx, np, pool); err != nil {
		return fmt.Errorf("applying ModelPool NetworkPolicy: %w", err)
	}
	return nil
}

// applyRayAutoscalerEgress lets the autoscaler in a RayService pool's head pod reach the API server,
// where it adds and removes the pool's workers.
func (r *ModelPoolReconciler) applyRayAutoscalerEgress(ctx context.Context, pool *platformv1beta1.ModelPool) error {
	head := netpolicy.ModelPoolPodLabels(pool.Name)
	head["ray.io/node-type"] = "head"
	egress, err := r.APIServerEgress.Build(pool.Namespace, pool.Name+"-ray-apiserver", head)
	if err != nil {
		return err
	}
	if ray.Autoscales(pool) {
		err = r.Applier.Apply(ctx, egress, pool)
	} else {
		err = client.IgnoreNotFound(r.Delete(ctx, egress))
	}
	// The default mode renders a CiliumNetworkPolicy, also where the cluster serves none: such a pool
	// worked without the policy unless a default deny applies, so it is not failed for it.
	if apimeta.IsNoMatchError(err) {
		logf.FromContext(ctx).V(1).Info("Skipped the API server policy of a Ray pool, no CiliumNetworkPolicy is served", "pool", pool.Name)
		return nil
	}
	if err != nil {
		return fmt.Errorf("applying the Ray autoscaler's API server policy: %w", err)
	}
	return nil
}

// applyRayWorkerLimits sets a RayService pool's limits on the Ray clusters it has. KubeRay reads a
// worker group's counts only when it makes a cluster, and nothing else would bring a later change to
// it: Ray's autoscaler would keep a worker, and its GPU, for a pool allowed to scale to zero, or add none
// for one whose ceiling was raised. KubeRay does not count these fields as a change of the cluster.
func (r *ModelPoolReconciler) applyRayWorkerLimits(ctx context.Context, pool *platformv1beta1.ModelPool) error {
	clusters := &unstructured.UnstructuredList{}
	clusters.SetGroupVersionKind(ray.RayClusterGVK)
	if err := r.List(ctx, clusters, client.InNamespace(pool.Namespace), client.MatchingLabels{
		"ray.io/originated-from-crd": ray.RayServiceGVK.Kind, "ray.io/originated-from-cr-name": pool.Name,
	}); err != nil {
		return fmt.Errorf("listing the pool's RayClusters: %w", err)
	}
	floor, ceiling := int64(pool.Spec.Autoscaling.MinReplicas), int64(pool.Spec.Autoscaling.MaxReplicas)
	for i := range clusters.Items {
		cluster := &clusters.Items[i]
		before := cluster.DeepCopy()
		groups, _, err := unstructured.NestedSlice(cluster.Object, "spec", "workerGroupSpecs")
		if err != nil {
			return fmt.Errorf("reading RayCluster %s: %w", cluster.GetName(), err)
		}
		for _, g := range groups {
			group, ok := g.(map[string]any)
			if !ok {
				continue
			}
			group["minReplicas"], group["maxReplicas"] = floor, ceiling
			// The count is the autoscaler's, where there is one. KAI refuses one below the floor.
			if n, _ := group["replicas"].(int64); n < floor || !ray.Autoscales(pool) {
				group["replicas"] = floor
			}
		}
		if err := unstructured.SetNestedSlice(cluster.Object, groups, "spec", "workerGroupSpecs"); err != nil {
			return fmt.Errorf("setting RayCluster %s: %w", cluster.GetName(), err)
		}
		if equality.Semantic.DeepEqual(before.Object, cluster.Object) {
			continue
		}
		// The patch holds the whole list, so it must not undo what the autoscaler wrote since.
		patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
		if err := r.Patch(ctx, cluster, patch); err != nil {
			return fmt.Errorf("patching RayCluster %s: %w", cluster.GetName(), err)
		}
	}
	return nil
}

func (r *ModelPoolReconciler) ollamaStandaloneImage() string {
	if r.OllamaStandaloneImage != "" {
		return r.OllamaStandaloneImage
	}
	return defaultOllamaStandaloneImage
}

// registerRouter registers a Serving pool in the model router under litellm.PoolModelName,
// routed to endpoint as an OpenAI-compatible upstream serving spec.baseModel, and records the
// outcome in status (liteLLMModelName + RouterRegistered). Idempotent; a moved endpoint is
// updated in place. The caller writes status.
func (r *ModelPoolReconciler) registerRouter(ctx context.Context, pool *platformv1beta1.ModelPool, endpoint, apiKey string, headers map[string]string) error {
	if r.LiteLLM == nil {
		pool.Status.LiteLLMModelName = ""
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionRouterRegistered,
			metav1.ConditionFalse, "RouterDisabled", "LiteLLM is not configured; agents reach servingEndpoint directly")
		return nil
	}
	name := litellm.PoolModelName(pool.Namespace, pool.Name)
	spec := litellm.ModelSpec{
		Name: name, ID: name,
		UpstreamModel: "openai/" + pool.Spec.BaseModel,
		APIBase:       endpoint,
		APIKey:        apiKey,
		ExtraHeaders:  headers,
		Info:          map[string]string{"agentidp_pool": pool.Namespace + "/" + pool.Name, "agentidp_engine": poolEngine(pool)},
	}
	err := r.LiteLLM.EnsureModel(ctx, spec)
	if err == nil {
		err = r.registerObjectives(ctx, pool, spec)
	}
	if err != nil {
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionRouterRegistered,
			metav1.ConditionFalse, "RegistrationFailed", err.Error())
		return fmt.Errorf("registering pool in the model router: %w", err)
	}
	pool.Status.LiteLLMModelName = name
	setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionRouterRegistered,
		metav1.ConditionTrue, "Registered", "")
	return nil
}

// Reconcile drives pool toward Serving via the mode-selected backend.
func (r *ModelPoolReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	pool := &platformv1beta1.ModelPool{}
	if err := r.Get(ctx, req.NamespacedName, pool); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !pool.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, pool)
	}

	if !controllerutil.ContainsFinalizer(pool, platformv1beta1.Finalizer) {
		controllerutil.AddFinalizer(pool, platformv1beta1.Finalizer)
		if err := r.Update(ctx, pool); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	artifact, ready, err := r.checkArtifact(ctx, pool)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ready {
		if err := r.Status().Update(ctx, pool); err != nil {
			return ctrl.Result{}, err
		}
		// Same no-watch gap as reconcileRayService/reconcileStandalone: nothing
		// re-triggers this ModelPool's Reconcile when the referenced ModelArtifact later
		// becomes Verified, so this must poll rather than wait.
		return ctrl.Result{RequeueAfter: modelPoolRequeueInterval}, nil
	}

	if msg := r.unsupportedGPU(pool); msg != "" {
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing,
			metav1.ConditionFalse, "UnsupportedHardware", msg)
		return ctrl.Result{}, r.Status().Update(ctx, pool)
	}
	nimClass, err := r.nimClassOf(ctx, pool)
	if err != nil {
		return ctrl.Result{}, err
	}
	if nimClass != nil {
		return r.reconcileNIM(ctx, pool, artifact, nimClass)
	}
	if artifact.Spec.Format == "image" {
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing, metav1.ConditionFalse, reasonNIMUnsupported,
			fmt.Sprintf("ModelArtifact %s is an image that serves its model (a NIM): serve it on a ServingClass with provider nim", artifact.Name))
		return ctrl.Result{}, r.Status().Update(ctx, pool)
	}
	if pool.Spec.Serving.Mode == servingModeStandalone {
		return r.reconcileStandalone(ctx, pool, artifact)
	}
	return r.reconcileRayService(ctx, pool, artifact)
}

// kaiMemoryIsolated reports whether KAI caps a shared pod's GPU memory at its share here.
func (r *ModelPoolReconciler) kaiMemoryIsolated() bool {
	return r.ServingScheduler == kai.ServingSchedulerKAI && r.KAIGPUSharingMode == kai.GPUSharingHamiCore
}

// unsupportedGPU says why pool's GPU cannot be allocated the way this operator allocates GPUs
// ("" when it can): DRA allocation serves Standalone pools with whole GPUs, and a KAI share needs
// KAI to schedule the pool's pods.
func (r *ModelPoolReconciler) unsupportedGPU(pool *platformv1beta1.ModelPool) string {
	h := pool.Spec.Hardware
	if hardware.KAIShare(h) && r.GPUAllocation != hardware.AllocationDRA {
		switch {
		case r.ServingScheduler != kai.ServingSchedulerKAI:
			return "hardware.fractional kai is KAI Scheduler's GPU sharing, and KAI does not schedule serving pods here (the chart's kai.enabled)"
		case pool.Spec.Serving.Mode != servingModeStandalone:
			return "a KAI GPU share serves Standalone pools: Ray counts a worker's GPUs from its nvidia.com/gpu limit, which a shared pod has none of"
		}
	}
	if r.GPUAllocation != hardware.AllocationDRA || !hardware.Accelerated(h) {
		return ""
	}
	if h.Fractional != "" && h.Fractional != "none" {
		return "GPUs are allocated by DRA here, which shares no GPU: set hardware.fractional to none"
	}
	if pool.Spec.Serving.Mode != servingModeStandalone {
		return "GPUs are allocated by DRA here, which this operator does for Standalone pools only: set serving.mode Standalone"
	}
	return ""
}

// gpuClaim applies the pool's ResourceClaimTemplate when GPUs are allocated by DRA and the pool
// asks for one, and answers its name ("" otherwise).
func (r *ModelPoolReconciler) gpuClaim(ctx context.Context, pool *platformv1beta1.ModelPool) (string, error) {
	if r.GPUAllocation != hardware.AllocationDRA || !hardware.Accelerated(pool.Spec.Hardware) {
		return "", nil
	}
	t := hardware.ClaimTemplate(pool.Name+"-gpu", pool.Namespace, pool.Spec.Hardware)
	if err := r.Applier.Apply(ctx, t, pool); err != nil {
		return "", fmt.Errorf("applying the pool's GPU ResourceClaimTemplate: %w", err)
	}
	return t.Name, nil
}

// checkArtifact resolves pool's referenced ModelArtifact and reports ArtifactReady. Returns
// the artifact (its status.uri is where the onboarding pipeline put it — the engines load
// from there, see pkg/backends/modelsync — and its spec.source is the engine-side fallback)
// and whether the pool may proceed to build its serving backend.
func (r *ModelPoolReconciler) checkArtifact(
	ctx context.Context, pool *platformv1beta1.ModelPool,
) (artifact *platformv1beta1.ModelArtifact, ready bool, err error) {
	artifact = &platformv1beta1.ModelArtifact{}
	getErr := r.Get(ctx, client.ObjectKey{Namespace: pool.Namespace, Name: pool.Spec.ArtifactRef}, artifact)
	switch {
	case apierrors.IsNotFound(getErr):
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionArtifactReady,
			metav1.ConditionFalse, "ArtifactNotFound", "ModelArtifact "+pool.Spec.ArtifactRef+" not found")
		return nil, false, nil
	case getErr != nil:
		return nil, false, getErr
	}

	verified := conditionTrue(artifact.Status.Conditions, platformv1beta1.ConditionVerified)
	licenseApproved := conditionTrue(artifact.Status.Conditions, platformv1beta1.ConditionLicenseApproved)
	if !verified || !licenseApproved {
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionArtifactReady,
			metav1.ConditionFalse, "ArtifactNotVerified",
			fmt.Sprintf("ModelArtifact %s: verified=%v licenseApproved=%v", pool.Spec.ArtifactRef, verified, licenseApproved))
		return nil, false, nil
	}

	setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionArtifactReady,
		metav1.ConditionTrue, "ArtifactVerified", "")
	return artifact, true, nil
}

// reconcileStandalone applies the engine's Deployment+Service (spec.serving.engine, M8b: vllm
// or sglang — two builders with one shape, so this function never learns engine flags) and
// applyEngine applies a Standalone pool's engine (its GPU claim, prefill replicas, Deployment,
// Service, autoscaling and NetworkPolicy) and its class's objects, and answers the adapters loaded.
// A disaggregated pool's prefill step replaces *dep with the decode Deployment, which the caller
// then reads.
func (r *ModelPoolReconciler) applyEngine(ctx context.Context, pool *platformv1beta1.ModelPool, load modelsync.Load, pc poolClass,
	depp **appsv1.Deployment, svc *corev1.Service, port int32, queue string, zero bool) ([]string, error) {
	claim, err := r.gpuClaim(ctx, pool)
	if err != nil {
		return nil, err
	}
	if err := r.reconcilePrefill(ctx, pool, load, claim, queue, depp); err != nil {
		return nil, err
	}
	dep := *depp
	if claim != "" {
		hardware.UseClaim(&dep.Spec.Template.Spec, claim)
	}
	if queue != "" {
		kai.Schedule(&dep.Spec.Template, queue)
	}
	if zero {
		dep.Spec.Replicas = nil // KEDA's
	}
	if pool.Spec.Autoscaling.StandaloneHPA() || pc.autoscaler != "" || zero {
		if err := r.handOffReplicas(ctx, dep.Namespace, dep.Name); err != nil {
			return nil, err
		}
	}
	if err := r.Applier.Apply(ctx, dep, pool); err != nil {
		return nil, fmt.Errorf("applying Standalone Deployment: %w", err)
	}
	if err := r.Applier.Apply(ctx, svc, pool); err != nil {
		return nil, fmt.Errorf("applying Standalone Service: %w", err)
	}
	if err := r.reconcilePoolHPA(ctx, pool, dep.Name, pc.autoscaler != "", zero); err != nil {
		return nil, err
	}
	if err := r.applyPoolNetworkPolicy(ctx, pool, port, pc.class != nil); err != nil {
		return nil, err
	}
	if pc.class == nil {
		return nil, nil
	}
	return r.reconcileClassObjects(ctx, pool, pc, dep.Name)
}

// buildEngine is a Standalone pool's engine Deployment and Service, its endpoint and port, with
// its serving class's wiring (vLLM only).
func (r *ModelPoolReconciler) buildEngine(ctx context.Context, pool *platformv1beta1.ModelPool, load modelsync.Load,
	pc poolClass) (*appsv1.Deployment, *corev1.Service, string, int32, error) {
	switch pool.Spec.Serving.Engine {
	case platformv1beta1.ServingEngineSGLang:
		return sglangstandalone.BuildDeployment(pool, r.sglangStandaloneImage(), load, r.kaiMemoryIsolated()), sglangstandalone.BuildService(pool),
			sglangstandalone.Endpoint(pool), sglangstandalone.ServingPort, nil
	case platformv1beta1.ServingEngineOllama:
		return ollamastandalone.BuildDeployment(pool, r.ollamaStandaloneImage(), load), ollamastandalone.BuildService(pool),
			ollamastandalone.Endpoint(pool), ollamastandalone.ServingPort, nil
	}
	// "" (pre-M8b objects) and vllm
	aliases, err := r.canaryAliases(ctx, pool)
	if err != nil {
		return nil, nil, "", 0, err
	}
	dep := vllmstandalone.BuildDeployment(pool, r.vllmStandaloneImage(), load, r.kaiMemoryIsolated(), aliases...)
	if pc.class != nil {
		r.wireClass(pool, pc, dep)
		if pc.adapters && len(pool.Spec.Adapters) > 0 {
			// The pool's runtime sidecar reads the store with the pool's own copy of its credentials.
			if err := r.ensureModelStoreSecret(ctx, pool); err != nil {
				return nil, nil, "", 0, err
			}
		}
	}
	return dep, vllmstandalone.BuildService(pool), vllmstandalone.Endpoint(pool), vllmstandalone.ServingPort, nil
}

// routeInferencePool is where the router calls the pool, and with which key. In InferencePool mode,
// once the Gateway path is whole (picker Ready, pool, route and key policy accepted), that is the
// Gateway, with the pool's route key. Until then it stays the pool's own Service (endpoint), so
// switching a live pool's routing never interrupts its agents; InferencePoolRouted says what the
// Gateway path still waits for.
func (r *ModelPoolReconciler) routeInferencePool(ctx context.Context, pool *platformv1beta1.ModelPool, endpoint string, port int32,
) (string, string, time.Duration, error) {
	if !usesInferencePool(pool) {
		if err := r.cleanupInferencePool(ctx, pool); err != nil {
			return "", "", 0, err
		}
		apimeta.RemoveStatusCondition(&pool.Status.Conditions, conditionInferencePoolRouted)
		return endpoint, poolUpstreamAPIKey, 0, nil
	}
	gwEndpoint, key, routed, msg, err := r.reconcileInferencePool(ctx, pool, port)
	if err == nil {
		err = r.reconcileObjectives(ctx, pool)
	}
	switch {
	case err != nil:
		return "", "", 0, err
	case routed:
		setCondition(&pool.Status.Conditions, pool.Generation, conditionInferencePoolRouted, metav1.ConditionTrue, "Routed", "")
		return gwEndpoint, key, 0, nil
	case r.GatewayName == "":
		setCondition(&pool.Status.Conditions, pool.Generation, conditionInferencePoolRouted, metav1.ConditionFalse, reasonGatewayNotConfigured, msg)
		return endpoint, poolUpstreamAPIKey, 0, nil
	}
	setCondition(&pool.Status.Conditions, pool.Generation, conditionInferencePoolRouted, metav1.ConditionFalse, "Waiting", msg)
	return endpoint, poolUpstreamAPIKey, inferencePoolRequeue, nil
}

// polls the Deployment for readiness.
func (r *ModelPoolReconciler) reconcileStandalone(
	ctx context.Context, pool *platformv1beta1.ModelPool, artifact *platformv1beta1.ModelArtifact,
) (ctrl.Result, error) {
	source := artifact.Spec.Source
	sourceRef := source.Ref
	if pool.Spec.Serving.Engine == platformv1beta1.ServingEngineOllama {
		sourceRef = ollamastandalone.ModelRef(source.Type, source.Ref)
	}
	load := modelsync.Plan(pool, artifact.Name, artifact.Status.URI, sourceRef, r.syncOptions())
	if load.Synced() {
		if err := r.ensureModelStoreSecret(ctx, pool); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.ensureCachePVC(ctx, pool); err != nil {
		return ctrl.Result{}, err
	}
	pc, served, err := r.servingClass(ctx, pool)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !served {
		// The pool waits for its class: serving without it would drop what the class is for.
		return ctrl.Result{RequeueAfter: modelPoolRequeueInterval}, r.Status().Update(ctx, pool)
	}
	queue, problem, err := r.kaiQueue(ctx, pool)
	if err != nil {
		return ctrl.Result{}, err
	}
	if problem != "" {
		return r.waitForKAIQueue(ctx, pool, problem)
	}
	dep, svc, endpoint, port, err := r.buildEngine(ctx, pool, load, pc)
	if err != nil {
		return ctrl.Result{}, err
	}
	// zero: the pool may stop, because the router's calls to it go through the interceptor.
	zero, routed := r.scalesToZero(pool), false
	if zero {
		if routed, err = r.applyInterceptorRoute(ctx, pool, svc.Name, port); err != nil {
			return ctrl.Result{}, err
		}
		zero = conditionTrue(pool.Status.Conditions, conditionScaleToZeroRouted)
		routed = routed || zero
	}
	loaded, err := r.applyEngine(ctx, pool, load, pc, &dep, svc, port, queue, zero)
	if err != nil {
		return ctrl.Result{}, err
	}
	endpoint, routeKey, requeue, err := r.routeInferencePool(ctx, pool, endpoint, port)
	if err != nil {
		return ctrl.Result{}, err
	}

	pool.Status.ServingEndpoint = endpoint
	live, reason, msg, err := r.servingDeployments(ctx, pool, dep.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	serving := "DeploymentReady"
	if why := asleep(live, time.Now()); zero && reason != "" && why != "" {
		reason, serving = "", why
	}
	if reason != "" {
		pool.Status.Replicas = 0
		pool.Status.HeadReady = false
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing,
			metav1.ConditionFalse, reason, msg)
		if err := r.Status().Update(ctx, pool); err != nil {
			return ctrl.Result{}, err
		}
		// Poll, don't wait for the next spec/metadata change: this reconciler has no
		// watch on the Deployment it owns (verified live, Aug 2026 — without this, a real
		// vLLM pod's multi-minute model download+JIT-compile finished long before the
		// ModelPool's own status ever caught up, since nothing ever re-triggered
		// Reconcile). Same self-polling pattern as ModelArtifactReconciler.
		return ctrl.Result{RequeueAfter: modelPoolRequeueInterval}, nil
	}

	pool.Status.Replicas = live.Status.ReadyReplicas
	pool.Status.HeadReady = true // Standalone has no separate head; the single Deployment IS the pool.
	setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing,
		metav1.ConditionTrue, serving, msg)
	var headers map[string]string
	if routed {
		endpoint, headers = r.interceptorEndpoint(), poolHeaders(pool)
	}
	registerErr := r.registerRouter(ctx, pool, endpoint, routeKey, headers)
	if registerErr == nil {
		registerErr = r.registerAdapters(ctx, pool, loaded)
	}
	if r.scalesToZero(pool) {
		requeue = modelPoolRequeueInterval // nothing watches the route or the Deployment
	}
	if err := r.settleInterceptorRoute(ctx, pool, svc.Name, routed, zero, registerErr == nil); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Status().Update(ctx, pool); err != nil {
		return ctrl.Result{}, err
	}
	if pc.adapters && len(loaded) < len(pool.Spec.Adapters) && requeue == 0 {
		requeue = modelPoolRequeueInterval // nothing watches a ModelAdapter's status
	}
	return ctrl.Result{RequeueAfter: requeue}, registerErr
}

func (r *ModelPoolReconciler) reconcileRayService(
	ctx context.Context, pool *platformv1beta1.ModelPool, artifact *platformv1beta1.ModelArtifact,
) (ctrl.Result, error) {
	loraPrefix := ""
	if len(pool.Spec.Adapters) > 0 {
		loraPrefix = fmt.Sprintf("s3://%s/loras/%s/%s/", cmp.Or(r.ModelStoreBucket, defaultObjectStoreBucket), pool.Namespace, pool.Name)
	}
	// Ray Serve LLM loads an s3:// model source itself (no init container): the onboarded
	// artifact's store URI when there is one, the source reference otherwise.
	modelSource := artifact.Spec.Source.Ref
	if modelsync.IsS3(artifact.Status.URI) {
		modelSource = artifact.Status.URI
	}
	if modelsync.IsS3(modelSource) || loraPrefix != "" {
		if err := r.ensureModelStoreSecret(ctx, pool); err != nil {
			return ctrl.Result{}, err
		}
	}

	queue, problem, err := r.kaiQueue(ctx, pool)
	if err != nil {
		return ctrl.Result{}, err
	}
	if problem != "" {
		return r.waitForKAIQueue(ctx, pool, problem)
	}
	rs, err := ray.BuildRayService(pool, modelSource, loraPrefix, ray.Options{
		Image: r.rayServeImage(), RayVersion: r.rayVersion(), VolcanoQueue: r.VolcanoQueue, KAIQueue: queue,
		ModelStoreEndpoint: r.ModelStoreEndpoint, ModelStoreRegion: r.modelStoreRegion(),
	})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("building RayService: %w", err)
	}
	if err := r.Applier.Apply(ctx, rs, pool); err != nil {
		return ctrl.Result{}, fmt.Errorf("applying RayService: %w", err)
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(ray.RayServiceGVK)
	if err := r.Get(ctx, client.ObjectKey{Namespace: rs.GetNamespace(), Name: rs.GetName()}, live); err != nil {
		return ctrl.Result{}, fmt.Errorf("getting RayService: %w", err)
	}
	if err := r.applyPoolNetworkPolicy(ctx, pool, ray.ServingPort, false); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.applyRayAutoscalerEgress(ctx, pool); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.applyRayWorkerLimits(ctx, pool); err != nil {
		return ctrl.Result{}, err
	}

	pool.Status.ServingEndpoint = fmt.Sprintf("http://%s-serve-svc.%s.svc.cluster.local:8000/v1", pool.Name, pool.Namespace)
	// KubeRay v1.6.2's RayService reports readiness via a standard status.conditions[]
	// entry (type "Ready") — verified live against a real install; there is no
	// status.serviceStatus string field (that was this reconciler's original, wrong
	// assumption, caught only by inspecting a real RayService object's status).
	rsConditions, found, _ := unstructured.NestedSlice(live.Object, "status", "conditions")
	ready, readyMessage := rayServiceReadyCondition(rsConditions)
	switch {
	case ready == metav1.ConditionTrue:
		pool.Status.HeadReady = true
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing,
			metav1.ConditionTrue, "RayServiceRunning", "")
		registerErr := r.registerRouter(ctx, pool, pool.Status.ServingEndpoint, poolUpstreamAPIKey, nil)
		if err := r.Status().Update(ctx, pool); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, registerErr
	case !found || ready == "":
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing,
			metav1.ConditionUnknown, "RayServiceStatusUnknown", "KubeRay has not reported a Ready condition yet")
	default:
		pool.Status.HeadReady = false
		reason, msg := "RayServiceNotRunning", readyMessage
		why, err := r.rayUnschedulable(ctx, live)
		if err != nil {
			return ctrl.Result{}, err
		}
		if why != "" {
			reason, msg = reasonUnschedulable, why
		}
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing,
			metav1.ConditionFalse, reason, msg)
	}

	if err := r.Status().Update(ctx, pool); err != nil {
		return ctrl.Result{}, err
	}
	// Poll, don't wait for the next spec/metadata change: this reconciler has no watch on
	// the RayService it owns (verified live, Aug 2026 — a real RayCluster starting up and
	// KubeRay updating status.conditions never on its own re-triggered this ModelPool's
	// Reconcile, so status stayed stuck at Unknown well past when KubeRay had already
	// moved it to False). Same self-polling pattern as ModelArtifactReconciler.
	return ctrl.Result{RequeueAfter: modelPoolRequeueInterval}, nil
}

// conditionKeyType/conditionKeyStatus/conditionKeyMessage are the map keys a
// metav1.Condition-shaped []any entry uses once read back off an unstructured object's
// status.conditions[] (e.g. RayServiceGVK's own status, or the fixtures
// setUnstructuredCondition builds for kagent object tests).
const (
	conditionKeyType    = "type"
	conditionKeyStatus  = "status"
	conditionKeyMessage = "message"
)

// rayServiceReadyConditionType is the standard condition type name KubeRay v1.6.2's
// RayService reports overall readiness under.
const rayServiceReadyConditionType = "Ready"

// rayServiceReadyCondition finds the "Ready"-typed entry in a RayService's
// status.conditions[] (a raw []any from unstructured.NestedSlice) and returns its status
// and message.
func rayServiceReadyCondition(conditions []any) (metav1.ConditionStatus, string) {
	for _, c := range conditions {
		entry, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if entry[conditionKeyType] != rayServiceReadyConditionType {
			continue
		}
		status, _ := entry[conditionKeyStatus].(string)
		message, _ := entry[conditionKeyMessage].(string)
		return metav1.ConditionStatus(status), message
	}
	return "", ""
}

func (r *ModelPoolReconciler) reconcileDelete(
	ctx context.Context, pool *platformv1beta1.ModelPool,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(pool, platformv1beta1.Finalizer) {
		return ctrl.Result{}, nil
	}

	inUse, err := r.referencedByManagedAgent(ctx, pool)
	if err != nil {
		return ctrl.Result{}, err
	}
	if inUse {
		setCondition(&pool.Status.Conditions, pool.Generation, platformv1beta1.ConditionServing,
			metav1.ConditionFalse, "PoolInUse", "one or more ManagedAgents still reference this pool via spec.model.modelPoolRef")
		if err := r.Status().Update(ctx, pool); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: modelArtifactRequeueInterval}, nil
	}

	// Deregister from the router before the finalizer goes: a deleted pool must stop being
	// a routable model, or agents would keep requesting a name that leads nowhere.
	if r.LiteLLM != nil {
		if err := r.LiteLLM.DeleteModel(ctx, litellm.PoolModelName(pool.Namespace, pool.Name)); err != nil {
			return ctrl.Result{}, fmt.Errorf("deregistering pool from the model router: %w", err)
		}
		for _, o := range pool.Status.Objectives {
			if err := r.LiteLLM.DeleteModel(ctx, litellm.PoolObjectiveModelName(pool.Namespace, pool.Name, o)); err != nil {
				return ctrl.Result{}, fmt.Errorf("deregistering objective %q from the model router: %w", o, err)
			}
		}
		if err := r.deregisterAdapters(ctx, pool, nil); err != nil {
			return ctrl.Result{}, err
		}
	}
	controllerutil.RemoveFinalizer(pool, platformv1beta1.Finalizer)
	if err := r.Update(ctx, pool); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// referencedByManagedAgent reports whether any ManagedAgent in pool's namespace still
// pins spec.model.modelPoolRef to it — deletion is blocked while true (PoolInUse) so a
// pool is never yanked out from under an agent actively serving off it.
func (r *ModelPoolReconciler) referencedByManagedAgent(ctx context.Context, pool *platformv1beta1.ModelPool) (bool, error) {
	list := &platformv1beta1.ManagedAgentList{}
	if err := r.List(ctx, list, client.InNamespace(pool.Namespace)); err != nil {
		return false, fmt.Errorf("listing ManagedAgents: %w", err)
	}
	for _, ma := range list.Items {
		if ma.Spec.Model.ModelPoolRef == pool.Name {
			return true, nil
		}
	}
	return false, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ModelPoolReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.ModelPool{}).
		Named("modelpool").
		// A canary's changes (created, Serving, weight) re-render its primary's weighted route.
		Watches(&platformv1beta1.ModelPool{}, handler.EnqueueRequestsFromMapFunc(primaryOfCanary())).
		// A serving class's changes (Ready, its adapters or autoscaler) re-render its pools.
		Watches(&platformv1beta1.ServingClass{}, handler.EnqueueRequestsFromMapFunc(r.poolsOfClass)).
		// On KAI, a namespace's Workspaces name its pools' queue: a binding made later moves them.
		Watches(&platformv1beta1.Workspace{}, handler.EnqueueRequestsFromMapFunc(r.poolsInWorkspaceNamespace)).
		Complete(r)
}
