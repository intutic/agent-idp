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
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/fleet"
	"github.com/intutic/agent-idp/pkg/litellm"
	"github.com/intutic/agent-idp/pkg/metering"
	"github.com/intutic/agent-idp/pkg/sandboxclass"
)

// reportInterval is how often a spoke re-reports an unchanged agent, so the hub's lastReportTime
// says the cluster is still there.
const reportInterval = time.Minute

// FleetReporterReconciler runs on a member cluster (Fleet v2 F3). For every agent the hub placed
// here it keeps a PlacedAgentReport with the agent's full status in this cluster's namespace on
// the hub, and deletes it when the agent goes. Where this cluster meters (Usage set), it also
// reports the agent's usage here, by hour: in the report, and in the agent's own
// status.reportedUsage, which a Karmada hub reads instead. It reaches the hub with the kubeconfig OCM's add-on
// registration issued for the reporter add-on, whose permissions stop at that one namespace;
// until the add-on is registered there is nothing to report to, and it waits.
type FleetReporterReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Namespace is the operator's namespace, where the add-on's ConfigMap and hub kubeconfig land.
	Namespace string
	// Version is this operator's version, reported to the hub.
	Version string
	// Usage is this cluster's usage store; nil where it runs no metering (the light spoke
	// profile), which reports none.
	Usage HourlyUsageSource

	mu        sync.Mutex
	hub       client.Client
	hubSecret string // resourceVersion of the Secret hub was built from
}

// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=clusterclaims,verbs=get;create;update

// HourlyUsageSource is the part of the usage store the reporter reads.
type HourlyUsageSource interface {
	HourlyTotals(ctx context.Context, agent string, from, to time.Time) ([]metering.HourlyTotal, error)
}

// Reconcile reports one placed agent, or withdraws its report.
func (r *FleetReporterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ma := &platformv1beta1.ManagedAgent{}
	err := r.Get(ctx, req.NamespacedName, ma)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	placed := err == nil && ma.DeletionTimestamp.IsZero() && ma.Labels[platformv1beta1.LabelPlacedByHub] == "true"
	var usage []platformv1beta1.ReportedUsage
	if placed {
		if usage, err = r.reportedUsage(ctx, ma, time.Now()); err != nil {
			return ctrl.Result{}, err
		}
		judged, err := r.reportedEfficiency(ctx, ma)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.record(ctx, ma, usage, judged); err != nil {
			return ctrl.Result{}, err
		}
	}

	hub, cluster, err := r.hubClient(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	if hub == nil {
		// No OCM registration (yet, or ever on a Karmada member, whose hub reads the status above).
		logf.FromContext(ctx).V(1).Info("reporter add-on not registered; no report to write", "namespace", r.Namespace)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	key := client.ObjectKey{Namespace: cluster, Name: fleet.WorkName(req.Namespace, req.Name)}
	if !placed {
		report := &platformv1beta1.PlacedAgentReport{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
		if err := hub.Delete(ctx, report); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("withdrawing the report from the hub: %w", err)
		}
		return ctrl.Result{}, nil
	}

	spec := placedAgentReportSpec(ma, r.Version, time.Now())
	spec.Usage = usage
	report := &platformv1beta1.PlacedAgentReport{}
	switch err := hub.Get(ctx, key, report); {
	case apierrors.IsNotFound(err):
		report = &platformv1beta1.PlacedAgentReport{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}, Spec: spec}
		if err := hub.Create(ctx, report); err != nil {
			return ctrl.Result{}, fmt.Errorf("reporting to the hub: %w", err)
		}
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("reading the report on the hub: %w", err)
	default:
		report.Spec = spec
		if err := hub.Update(ctx, report); err != nil {
			return ctrl.Result{}, fmt.Errorf("reporting to the hub: %w", err)
		}
	}
	return ctrl.Result{RequeueAfter: reportInterval}, nil
}

// reportedUsage is ma's usage here over the last 25 hours (the current one included), by hour and
// meter; nil where this cluster runs no metering.
func (r *FleetReporterReconciler) reportedUsage(ctx context.Context, ma *platformv1beta1.ManagedAgent, now time.Time) ([]platformv1beta1.ReportedUsage, error) {
	if r.Usage == nil {
		return nil, nil
	}
	to := now.UTC().Truncate(time.Hour).Add(time.Hour)
	hours, err := r.Usage.HourlyTotals(ctx, litellm.KeyAlias(ma.Namespace, ma.Name), to.Add(-25*time.Hour), to)
	if err != nil {
		return nil, fmt.Errorf("reading the agent's usage: %w", err)
	}
	return reportedUsageOf(hours), nil
}

// reportedUsageOf converts hourly totals to their reported form, newest MaxReportedUsage kept.
func reportedUsageOf(hours []metering.HourlyTotal) []platformv1beta1.ReportedUsage {
	if len(hours) > platformv1beta1.MaxReportedUsage {
		hours = hours[len(hours)-platformv1beta1.MaxReportedUsage:]
	}
	var out []platformv1beta1.ReportedUsage
	for _, h := range hours {
		value, err := resource.ParseQuantity(strconv.FormatFloat(h.Value, 'f', -1, 64))
		if err != nil {
			continue // not a finite number
		}
		out = append(out, platformv1beta1.ReportedUsage{BucketStart: metav1.NewTime(h.Start.UTC()), Meter: string(h.Meter), Value: value})
	}
	return out
}

// reportedEfficiency is what this cluster's own report says of ma, nil where there is none.
func (r *FleetReporterReconciler) reportedEfficiency(ctx context.Context, ma *platformv1beta1.ManagedAgent) (*platformv1beta1.EfficiencyReportStatus, error) {
	report := &platformv1beta1.EfficiencyReport{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: ma.Namespace, Name: "managedagent-" + ma.Name}, report); err != nil {
		if err = client.IgnoreNotFound(err); err != nil {
			return nil, fmt.Errorf("reading the agent's EfficiencyReport: %w", err)
		}
		return nil, nil
	}
	report.Status.Candidates = nil
	return &report.Status, nil
}

// record keeps what ma's status reports to a hub at usage and judged.
func (r *FleetReporterReconciler) record(ctx context.Context, ma *platformv1beta1.ManagedAgent, usage []platformv1beta1.ReportedUsage,
	judged *platformv1beta1.EfficiencyReportStatus) error {
	if equality.Semantic.DeepEqual(ma.Status.ReportedUsage, usage) && equality.Semantic.DeepEqual(ma.Status.ReportedEfficiency, judged) {
		return nil
	}
	patch := client.MergeFrom(ma.DeepCopy())
	ma.Status.ReportedUsage, ma.Status.ReportedEfficiency = usage, judged
	if err := r.Status().Patch(ctx, ma, patch); err != nil {
		return fmt.Errorf("recording what the agent reports to its hub: %w", err)
	}
	return nil
}

// placedAgentReportSpec is the report for ma at now.
func placedAgentReportSpec(ma *platformv1beta1.ManagedAgent, version string, now time.Time) platformv1beta1.PlacedAgentReportSpec {
	conditions := ma.Status.Conditions
	if len(conditions) > 32 {
		conditions = conditions[:32]
	}
	return platformv1beta1.PlacedAgentReportSpec{
		AgentNamespace:     ma.Namespace,
		AgentName:          ma.Name,
		ObservedGeneration: ma.Status.ObservedGeneration,
		Phase:              string(ma.Status.Phase),
		Endpoint:           ma.Status.Endpoint,
		Conditions:         conditions,
		OperatorVersion:    version,
		ReportTime:         metav1.NewTime(now.UTC().Truncate(time.Second)),
	}
}

// hubClient returns a client for the hub and this cluster's name there, or nil until OCM's
// registration has written both. It is rebuilt whenever the Secret changes (certificate rotation).
func (r *FleetReporterReconciler) hubClient(ctx context.Context) (client.Client, string, error) {
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: fleet.ReporterConfigMap}, cm); err != nil {
		return nil, "", client.IgnoreNotFound(err)
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: fleet.ReporterHubKubeconfigSecret}, secret); err != nil {
		return nil, "", client.IgnoreNotFound(err)
	}
	cluster := cm.Data["clusterName"]
	if cluster == "" {
		return nil, "", nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hub != nil && r.hubSecret == secret.ResourceVersion {
		return r.hub, cluster, nil
	}
	cfg, err := hubRESTConfig(secret)
	if err != nil {
		return nil, "", err
	}
	hub, err := client.New(cfg, client.Options{Scheme: r.Scheme})
	if err != nil {
		return nil, "", fmt.Errorf("building the hub client: %w", err)
	}
	r.hub, r.hubSecret = hub, secret.ResourceVersion
	return hub, cluster, nil
}

// hubRESTConfig builds a REST config from an OCM add-on hub kubeconfig Secret. Its kubeconfig
// names the client certificate and key as files beside it (tls.crt, tls.key); the Secret holds
// them, so they are inlined.
func hubRESTConfig(secret *corev1.Secret) (*rest.Config, error) {
	kubeconfig, err := clientcmd.Load(secret.Data["kubeconfig"])
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", fleet.ReporterHubKubeconfigSecret, err)
	}
	for _, auth := range kubeconfig.AuthInfos {
		if crt, ok := secret.Data["tls.crt"]; ok {
			auth.ClientCertificate, auth.ClientCertificateData = "", crt
		}
		if key, ok := secret.Data["tls.key"]; ok {
			auth.ClientKey, auth.ClientKeyData = "", key
		}
	}
	cfg, err := clientcmd.NewDefaultClientConfig(*kubeconfig, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("using %s: %w", fleet.ReporterHubKubeconfigSecret, err)
	}
	cfg.Timeout = 30 * time.Second // a hub that accepts and never answers holds up no cycle here
	return cfg, nil
}

// SetupWithManager registers the reporter for agents the hub placed here.
func (r *FleetReporterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	placed := predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.GetLabels()[platformv1beta1.LabelPlacedByHub] == "true"
	})
	if err := mgr.Add(manager.RunnableFunc(r.claimVersion)); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1beta1.ManagedAgent{}, builder.WithPredicates(placed)).
		Named("fleetreporter").
		Complete(r)
}

// claimVersion keeps this cluster's operator-version.agentidp.io ClusterClaim at r.Version, every
// reportInterval, so the hub knows the version before any agent is placed here. A member without
// OCM (Karmada) has no ClusterClaim kind; its agents report the version instead.
func (r *FleetReporterReconciler) claimVersion(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("fleet-version-claim")
	ticker := time.NewTicker(reportInterval)
	defer ticker.Stop()
	for {
		if err := r.applyVersionClaim(ctx); err != nil && !meta.IsNoMatchError(err) {
			log.Error(err, "claiming the operator version")
		}
		if err := r.applySandboxClassesClaim(ctx); err != nil && !meta.IsNoMatchError(err) {
			log.Error(err, "claiming the Ready sandbox classes")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (r *FleetReporterReconciler) applyVersionClaim(ctx context.Context) error {
	return r.applyClaim(ctx, fleet.OperatorVersionClaim, r.Version)
}

// applySandboxClassesClaim keeps this cluster's sandbox-classes.agentidp.io ClusterClaim at the
// SandboxClasses Ready here, which the hub compares with what the FleetCluster asserts.
func (r *FleetReporterReconciler) applySandboxClassesClaim(ctx context.Context) error {
	classes := &platformv1beta1.SandboxClassList{}
	if err := r.List(ctx, classes); err != nil {
		return err
	}
	var ready []string
	for i := range classes.Items {
		// Only a class checked since its last edit: the hub places by this list, and a Ready from
		// before an edit is no promise about the class as it is now.
		if c := &classes.Items[i]; sandboxclass.Ready(c) == nil && c.Status.ObservedGeneration == c.Generation {
			ready = append(ready, c.Name)
		}
	}
	values := fleet.SandboxClassesClaimValues(ready)
	for i, v := range values {
		if err := r.applyClaim(ctx, fleet.SandboxClassesClaimName(i), v); err != nil {
			return err
		}
	}
	for i := len(values); i < fleet.MaxSandboxClassesClaims; i++ { // the continuations a longer list left
		claim := &unstructured.Unstructured{}
		claim.SetGroupVersionKind(fleet.ClusterClaimGVK)
		claim.SetName(fleet.SandboxClassesClaimName(i))
		if err := r.Delete(ctx, claim); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// applyClaim keeps the ClusterClaim name at value.
func (r *FleetReporterReconciler) applyClaim(ctx context.Context, name, value string) error {
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(fleet.ClusterClaimGVK)
	err := r.Get(ctx, client.ObjectKey{Name: name}, claim)
	if apierrors.IsNotFound(err) {
		claim.SetName(name)
		claim.Object["spec"] = map[string]any{"value": value}
		return r.Create(ctx, claim)
	}
	if err != nil {
		return err
	}
	if current, _, _ := unstructured.NestedString(claim.Object, "spec", "value"); current == value {
		return nil
	}
	claim.Object["spec"] = map[string]any{"value": value}
	return r.Update(ctx, claim)
}
