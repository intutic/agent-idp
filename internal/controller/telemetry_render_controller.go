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
	"log/slog"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/metering/otelconfig"
)

// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=telemetrypolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=tenants,verbs=get;list;watch

// telemetryConfigMapName is the ConfigMap cmd/usage-ingest mounts and hot-reloads (M16.3):
// one JSON-encoded TelemetrySettings per ManagedAgent, keyed by the agent's LiteLLM key
// alias. TelemetryRenderReconciler renders it.
const telemetryConfigMapName = "telemetry-policies"

// telemetryRenderHashAnnotation on telemetry-policies records the hash of everything the
// last render wrote (the per-agent map and the collector configuration). A trigger whose
// recomputed hash matches it writes nothing.
const telemetryRenderHashAnnotation = "agentidp.io/render-hash"

// telemetryRenderResync bounds how long a hand-deleted ConfigMap, or a collector Deployment
// that appeared after the last render, stays unrendered when no agent or policy changes.
// A resync that finds the hash unchanged writes nothing.
const telemetryRenderResync = 5 * time.Minute

// exportTargetOTLP is TelemetryExportSpec.Target's value for an external collector.
const exportTargetOTLP = "OTLP"

// billingCredentialsSecretName is the Secret in the system namespace the operator projects
// every billing TelemetryPolicy's credential into (one key per policy,
// billingCredentialKey) and the chart mounts into usage-ingest — which never reads the
// Kubernetes API itself.
const billingCredentialsSecretName = "billing-credentials"

// billingCredentialSecretKey is the key a TelemetryPolicy's credentialSecretRef Secret must carry.
const billingCredentialSecretKey = "token"

// billingCredentialKey names a policy's credential inside billing-credentials (and so the file
// usage-ingest reads): "<namespace>--<policy>", which cannot collide across namespaces.
func billingCredentialKey(tp *platformv1beta1.TelemetryPolicy) string {
	return tp.Namespace + "--" + tp.Name
}

// BillingReady reasons on a TelemetryPolicy.
const (
	reasonBillingSubjectsResolved    = "SubjectsResolved"
	reasonBillingNoBillingAccountRef = "NoBillingAccountRef"
	reasonBillingCredentialNotFound  = "CredentialSecretNotFound"
	reasonBillingNoAgents            = "NoAgents"
	billingSubjectFromTenantName     = "tenantName"
	billingSubjectFromBillingAccount = "tenantBillingAccountRef"
)

// billingPolicyState is what one billing TelemetryPolicy's render found, for its condition.
type billingPolicyState struct {
	policy   *platformv1beta1.TelemetryPolicy
	agents   int
	missing  []string // "<ns>/<agent> (tenant <t>)" without a subject
	token    string
	hasToken bool
}

// TelemetryRenderReconciler renders the cluster-wide telemetry configuration — the
// telemetry-policies ConfigMap usage-ingest mounts and, with Collector set, the OpenTelemetry
// Collector's configuration — from every ManagedAgent in the cluster, once per burst of
// changes rather than once per agent reconcile.
//
// Until 2026-09-25 the per-agent telemetry facet (TelemetryReconciler) re-rendered both
// objects on every ManagedAgent reconcile: N agents on a 30 s heartbeat meant N full
// recomputes (each resolving every agent's policy) and 2N server-side applies per 30 s,
// and a TelemetryPolicy edit reached the ConfigMap only when some agent's heartbeat next
// fired. This controller instead watches the two kinds the rendering depends on —
// ManagedAgents (create, delete, spec change; a status-only update is not a change) and
// TelemetryPolicies — and maps every event to one constant request, so the work queue
// collapses a burst into a single render. The rendered content is hashed onto the
// ConfigMap (telemetryRenderHashAnnotation); a trigger that recomputes the same hash
// writes nothing.
//
// The render is a full recompute and a full-object SSA apply under owner=nil: no single
// ManagedAgent may own a cluster-wide ConfigMap, and Applier.SetControllerReference would
// fail on the second agent's apply if one did (two controllers cannot both own one object).
//
// The controller renders once at startup too (a one-shot channel source): the collector
// Deployment's ConfigMap mount is not optional, and a cluster with metering but no agents
// yet is the normal first state.
type TelemetryRenderReconciler struct {
	Client  client.Client
	Applier *Applier

	// Collector, when set, makes this controller also render the OpenTelemetry Collector's
	// configuration (pkg/metering/otelconfig) into Collector.ConfigMapName next to
	// telemetry-policies, and pin its hash on the collector Deployment's pod template so the
	// collector restarts when an agent's export route or samplingPercent changes. Nil
	// (metering disabled, envtest) renders the telemetry-policies ConfigMap only.
	Collector *CollectorOptions

	// ConfigMapNamespace is where telemetry-policies is rendered — defaults to
	// defaultSystemNamespace (this operator's own install namespace, matching
	// SandboxReconciler.SystemNamespace's identical fallback convention) when empty.
	ConfigMapNamespace string
}

// CollectorOptions locates the OpenTelemetry Collector this operator configures — see
// TelemetryRenderReconciler.Collector.
type CollectorOptions struct {
	// ConfigMapName is the ConfigMap the collector Deployment mounts (key config.yaml); it
	// lives in the same namespace as telemetry-policies.
	ConfigMapName string
	// DeploymentName is the collector Deployment whose pod template carries the config hash.
	DeploymentName string
	// UsageIngestEndpoint is cmd/usage-ingest's otlphttp base URL, the never-sampled pipeline.
	UsageIngestEndpoint string
	// QueueDir is the collector's file_storage directory (the chart mounts the queue volume there).
	QueueDir string
}

const (
	// collectorConfigKey is the file name inside the collector ConfigMap.
	collectorConfigKey = "config.yaml"
	// collectorHashAnnotation on the collector's pod template ties a running collector to the
	// rendered configuration; changing it is what restarts the collector.
	collectorHashAnnotation = "agentidp.io/otel-config-hash"
	// collectorFieldManager owns exactly that annotation on the Helm-owned Deployment. Its own
	// manager, because a partial apply under the shared manager would claim the whole object
	// and strip what it omits (see ssa.go's doc and the ToolBinding precedent).
	collectorFieldManager = "agent-idp-operator-otel"
)

func (r *TelemetryRenderReconciler) configMapNamespace() string {
	if r.ConfigMapNamespace != "" {
		return r.ConfigMapNamespace
	}
	return defaultSystemNamespace
}

// request is the one request every watched event maps to; the work queue's own
// deduplication is what turns a burst of events into one render.
func (r *TelemetryRenderReconciler) request() reconcile.Request {
	return reconcile.Request{NamespacedName: client.ObjectKey{Namespace: r.configMapNamespace(), Name: telemetryConfigMapName}}
}

func (r *TelemetryRenderReconciler) mapToRequest(context.Context, client.Object) []reconcile.Request {
	return []reconcile.Request{r.request()}
}

// telemetryRendering is one recompute of everything this controller writes.
type telemetryRendering struct {
	// data is telemetry-policies' content: KeyAlias → JSON-encoded TelemetrySettings.
	data map[string]string
	// collector is the rendered collector configuration; empty without Collector.
	collector []byte
	// credentials is billing-credentials' content: billingCredentialKey → bearer token.
	credentials map[string]string
	// billing is every billing policy seen, for its BillingReady condition.
	billing map[client.ObjectKey]*billingPolicyState
	// hash covers data, collector and credentials.
	hash string
}

// Reconcile recomputes the rendering and writes it unless the live ConfigMap already
// carries its hash (and, with Collector set, the collector ConfigMap holds the same
// configuration). The request is ignored: there is exactly one.
func (r *TelemetryRenderReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	rendering, err := r.compute(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	current, err := r.isCurrent(ctx, rendering)
	if err != nil {
		return ctrl.Result{}, err
	}
	if current {
		return ctrl.Result{RequeueAfter: telemetryRenderResync}, nil
	}

	metricTelemetryRenders.Inc()
	cm := &corev1.ConfigMap{
		// TypeMeta must be set explicitly for the same reason SandboxReconciler's guardian
		// ConfigMap sets it — see that type's identical comment.
		TypeMeta: metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name: telemetryConfigMapName, Namespace: r.configMapNamespace(),
			Annotations: map[string]string{telemetryRenderHashAnnotation: rendering.hash},
		},
		Data: rendering.data,
	}
	if err := r.Applier.Apply(ctx, cm, nil); err != nil {
		return ctrl.Result{}, fmt.Errorf("rendering %s ConfigMap: %w", telemetryConfigMapName, err)
	}
	if err := r.renderCollector(ctx, rendering.collector); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.renderBilling(ctx, rendering); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("Rendered telemetry configuration", "agents", len(rendering.data), "billingPolicies", len(rendering.billing), "hash", rendering.hash)
	return ctrl.Result{RequeueAfter: telemetryRenderResync}, nil
}

// renderBilling writes billing-credentials (every billing policy's token under its key; an
// empty Secret when no policy bills, so the mount always exists) and each billing policy's
// BillingReady condition.
func (r *TelemetryRenderReconciler) renderBilling(ctx context.Context, rendering *telemetryRendering) error {
	// Data, not StringData: the apply owns the data keys it writes, so a policy that stops
	// billing (or loses its Secret) has its key pruned on the next render.
	data := make(map[string][]byte, len(rendering.credentials))
	for key, token := range rendering.credentials {
		data[key] = []byte(token)
	}
	secret := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{Kind: "Secret", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: billingCredentialsSecretName, Namespace: r.configMapNamespace()},
		Data:       data,
	}
	if err := r.Applier.Apply(ctx, secret, nil); err != nil {
		return fmt.Errorf("applying %s Secret: %w", billingCredentialsSecretName, err)
	}
	for _, state := range rendering.billing {
		status, reason, message := metav1.ConditionTrue, reasonBillingSubjectsResolved,
			fmt.Sprintf("%d agent(s) export to %s as %s", state.agents, state.policy.Spec.Billing.Endpoint, state.policy.Spec.Billing.Exporter)
		switch {
		case !state.hasToken:
			status, reason = metav1.ConditionFalse, reasonBillingCredentialNotFound
			message = fmt.Sprintf("Secret %s/%s has no %q key; nothing is exported until it does",
				state.policy.Namespace, state.policy.Spec.Billing.CredentialSecretRef, billingCredentialSecretKey)
		case len(state.missing) > 0:
			status, reason = metav1.ConditionFalse, reasonBillingNoBillingAccountRef
			message = "no billing subject, usage kept unexported: " + strings.Join(state.missing, ", ")
		case state.agents == 0:
			reason, message = reasonBillingNoAgents, "no ManagedAgent resolves to this policy yet"
		}
		if c := apimeta.FindStatusCondition(state.policy.Status.Conditions, platformv1beta1.ConditionBillingReady); c != nil &&
			c.Status == status && c.Reason == reason && c.Message == message && c.ObservedGeneration == state.policy.Generation {
			continue
		}
		tp := state.policy.DeepCopy()
		setCondition(&tp.Status.Conditions, tp.Generation, platformv1beta1.ConditionBillingReady, status, reason, message)
		if err := r.Client.Status().Update(ctx, tp); err != nil {
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				continue // the next render sees the fresh object
			}
			return fmt.Errorf("updating BillingReady on TelemetryPolicy %s/%s: %w", tp.Namespace, tp.Name, err)
		}
	}
	return nil
}

// billingFor resolves agent's BillingSettings under tp — nil, with the reason appended to
// state.missing, when the agent's tenant yields no subject.
func (r *TelemetryRenderReconciler) billingFor(ctx context.Context, agent *platformv1beta1.ManagedAgent, tp *platformv1beta1.TelemetryPolicy, state *billingPolicyState) (*metering.BillingSettings, error) {
	spec := tp.Spec.Billing
	state.agents++
	subject := ""
	if agent.Spec.TenantRef == "" {
		state.missing = append(state.missing, agent.Namespace+"/"+agent.Name+" (no tenant)")
		return nil, nil
	}
	if spec.SubjectFrom == billingSubjectFromTenantName {
		subject = agent.Spec.TenantRef
	} else {
		tenant := &platformv1beta1.Tenant{}
		if err := r.Client.Get(ctx, client.ObjectKey{Name: agent.Spec.TenantRef}, tenant); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("reading Tenant %s: %w", agent.Spec.TenantRef, err)
			}
			state.missing = append(state.missing, agent.Namespace+"/"+agent.Name+" (tenant "+agent.Spec.TenantRef+" not found)")
			return nil, nil
		}
		subject = tenant.Spec.BillingAccountRef
		if subject == "" {
			state.missing = append(state.missing, agent.Namespace+"/"+agent.Name+" (tenant "+tenant.Name+" has no billingAccountRef)")
			return nil, nil
		}
	}
	return &metering.BillingSettings{Exporter: spec.Exporter, Endpoint: spec.Endpoint, Subject: subject,
		CredentialKey: billingCredentialKey(tp), Meters: spec.Meters, MemberReported: memberReportedBilling(spec.MemberReported)}, nil
}

// memberReportedBilling resolves memberReported into the operators whose clusters' reports are
// exported; nil (the block omitted) is metering's default, Platform clusters only.
func memberReportedBilling(m *platformv1beta1.MemberReportedBilling) map[string]bool {
	if m == nil {
		return nil
	}
	return map[string]bool{
		platformv1beta1.FleetClusterOperatorPlatform:   m.Platform != "Exclude",
		platformv1beta1.FleetClusterOperatorThirdParty: m.ThirdParty == "Include",
	}
}

// billingState returns (creating on first sight) the state for tp, reading its credential
// Secret once per render.
func (r *TelemetryRenderReconciler) billingState(ctx context.Context, tp *platformv1beta1.TelemetryPolicy, rendering *telemetryRendering) (*billingPolicyState, error) {
	key := client.ObjectKeyFromObject(tp)
	if state, ok := rendering.billing[key]; ok {
		return state, nil
	}
	state := &billingPolicyState{policy: tp}
	secret := &corev1.Secret{}
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: tp.Namespace, Name: tp.Spec.Billing.CredentialSecretRef}, secret)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return nil, fmt.Errorf("reading billing credential Secret %s/%s: %w", tp.Namespace, tp.Spec.Billing.CredentialSecretRef, err)
	default:
		if token := strings.TrimSpace(string(secret.Data[billingCredentialSecretKey])); token != "" {
			state.token, state.hasToken = token, true
			rendering.credentials[billingCredentialKey(tp)] = token
		}
	}
	rendering.billing[key] = state
	return state, nil
}

// isCurrent reports whether the live objects already hold rendering.
func (r *TelemetryRenderReconciler) isCurrent(ctx context.Context, rendering *telemetryRendering) (bool, error) {
	live := &corev1.ConfigMap{}
	err := r.Client.Get(ctx, r.request().NamespacedName, live)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading %s ConfigMap: %w", telemetryConfigMapName, err)
	}
	if live.Annotations[telemetryRenderHashAnnotation] != rendering.hash {
		return false, nil
	}
	credentials := &corev1.Secret{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: r.configMapNamespace(), Name: billingCredentialsSecretName}, credentials); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("reading %s Secret: %w", billingCredentialsSecretName, err)
	}
	if r.Collector == nil {
		return true, nil
	}
	collectorCM := &corev1.ConfigMap{}
	err = r.Client.Get(ctx, client.ObjectKey{Namespace: r.configMapNamespace(), Name: r.Collector.ConfigMapName}, collectorCM)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading %s ConfigMap: %w", r.Collector.ConfigMapName, err)
	}
	return collectorCM.Data[collectorConfigKey] == string(rendering.collector), nil
}

// compute resolves every ManagedAgent's telemetry settings and renders both objects' content
// without writing anything.
func (r *TelemetryRenderReconciler) compute(ctx context.Context) (*telemetryRendering, error) {
	var agents platformv1beta1.ManagedAgentList
	if err := r.Client.List(ctx, &agents); err != nil {
		return nil, fmt.Errorf("listing ManagedAgents: %w", err)
	}
	resolver := &TelemetryReconciler{Client: r.Client}

	rendering := &telemetryRendering{credentials: map[string]string{}, billing: map[client.ObjectKey]*billingPolicyState{}}
	data := make(map[string]string, len(agents.Items))
	var routes []otelconfig.Route
	for i := range agents.Items {
		agent := &agents.Items[i]
		if agent.DeletionTimestamp != nil {
			// The agent on its way out must not keep its export route (or its
			// telemetry-policies entry) alive; its deletion is what triggered this render.
			continue
		}
		settings, policy, _, _, err := resolver.resolvePolicy(ctx, agent)
		if err != nil {
			return nil, fmt.Errorf("resolving telemetry settings for %s/%s: %w", agent.Namespace, agent.Name, err)
		}
		if policy != nil && policy.Spec.Billing != nil {
			state, err := r.billingState(ctx, policy, rendering)
			if err != nil {
				return nil, err
			}
			if settings.Billing, err = r.billingFor(ctx, agent, policy, state); err != nil {
				return nil, err
			}
		}
		encoded, err := json.Marshal(settings)
		if err != nil {
			return nil, fmt.Errorf("encoding telemetry settings for %s/%s: %w", agent.Namespace, agent.Name, err)
		}
		alias := litellm.KeyAlias(agent.Namespace, agent.Name)
		data[alias] = string(encoded)
		if settings.ExportTarget == exportTargetOTLP {
			// CEL already holds the endpoint to an http(s) URL; a value that still fails here
			// (pre-CEL object) must not take every other agent's export down with it.
			if err := otelconfig.ValidateEndpoint(settings.ExportEndpoint); err != nil {
				slog.Warn("TelemetryPolicy export endpoint skipped", "agent", agent.Namespace+"/"+agent.Name, "err", err)
				continue
			}
			routes = append(routes, otelconfig.Route{Agent: alias, Endpoint: settings.ExportEndpoint, SamplingPercent: settings.SamplingPercent})
		}
	}

	// A billing policy no agent resolves to yet still projects its credential and reports
	// BillingReady, so the first agent exports at once.
	var policies platformv1beta1.TelemetryPolicyList
	if err := r.Client.List(ctx, &policies); err != nil {
		return nil, fmt.Errorf("listing TelemetryPolicies: %w", err)
	}
	for i := range policies.Items {
		if policies.Items[i].Spec.Billing == nil || policies.Items[i].DeletionTimestamp != nil {
			continue
		}
		if _, err := r.billingState(ctx, &policies.Items[i], rendering); err != nil {
			return nil, err
		}
	}
	rendering.data = data
	if r.Collector != nil {
		rendered, err := otelconfig.Render(otelconfig.Static{
			UsageIngestEndpoint: r.Collector.UsageIngestEndpoint, QueueDir: r.Collector.QueueDir,
		}, routes)
		if err != nil {
			return nil, fmt.Errorf("rendering collector config: %w", err)
		}
		rendering.collector = rendered
	}
	// json.Marshal writes map keys sorted, so the same content always hashes the same.
	hashed, err := json.Marshal(struct {
		Data        map[string]string `json:"data"`
		Collector   string            `json:"collector"`
		Credentials map[string]string `json:"credentials"`
	}{data, string(rendering.collector), rendering.credentials})
	if err != nil {
		return nil, fmt.Errorf("hashing telemetry rendering: %w", err)
	}
	rendering.hash = otelconfig.Hash(hashed)
	return rendering, nil
}

// renderCollector writes the collector configuration and pins its hash on the collector
// Deployment. A missing Deployment (metering disabled, chart not yet upgraded) is not an
// error: the ConfigMap is still rendered so the collector picks it up when it appears.
func (r *TelemetryRenderReconciler) renderCollector(ctx context.Context, rendered []byte) error {
	if r.Collector == nil {
		return nil
	}
	cm := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: r.Collector.ConfigMapName, Namespace: r.configMapNamespace()},
		Data:       map[string]string{collectorConfigKey: string(rendered)},
	}
	if err := r.Applier.Apply(ctx, cm, nil); err != nil {
		return fmt.Errorf("applying %s: %w", r.Collector.ConfigMapName, err)
	}

	patch := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": r.Collector.DeploymentName, "namespace": r.configMapNamespace()},
		"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
			"annotations": map[string]any{collectorHashAnnotation: otelconfig.Hash(rendered)},
		}}},
	}}
	err := r.Client.Patch(ctx, patch, client.Apply, //nolint:staticcheck // unstructured has no ApplyConfiguration; see Applier.Apply
		client.FieldOwner(collectorFieldManager), client.ForceOwnership)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("pinning %s on Deployment %s: %w", collectorHashAnnotation, r.Collector.DeploymentName, err)
	}
	return nil
}

// telemetryRenderTrigger admits the events a render depends on: create, delete and a spec
// change (generation). A ManagedAgent's status heartbeat and an AgentCard's refresh do not
// change what is rendered, so they are dropped here rather than hash-skipped after a
// full recompute. Setting deletionTimestamp bumps the generation too, so an agent's
// departure renders before its finalizers are done.
var telemetryRenderTrigger = predicate.GenerationChangedPredicate{}

// SetupWithManager registers the controller. It has no For(): the rendered objects are
// not custom resources, and every watched event maps to the one request.
func (r *TelemetryRenderReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// One event, delivered when the controller starts (after leader election), so a cluster
	// with no ManagedAgent or TelemetryPolicy yet still gets its collector configuration.
	startup := make(chan event.GenericEvent, 1)
	startup <- event.GenericEvent{Object: &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: r.configMapNamespace(), Name: telemetryConfigMapName},
	}}
	return ctrl.NewControllerManagedBy(mgr).
		Named("telemetryrender").
		// Two renders at once would race on the same objects; the queue holds one request
		// anyway, so a second worker could never do useful work.
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Watches(&platformv1beta1.ManagedAgent{}, handler.EnqueueRequestsFromMapFunc(r.mapToRequest),
			builder.WithPredicates(telemetryRenderTrigger)).
		Watches(&platformv1beta1.TelemetryPolicy{}, handler.EnqueueRequestsFromMapFunc(r.mapToRequest),
			builder.WithPredicates(telemetryRenderTrigger)).
		WatchesRawSource(source.Channel(startup, handler.EnqueueRequestsFromMapFunc(r.mapToRequest))).
		Complete(r)
}
