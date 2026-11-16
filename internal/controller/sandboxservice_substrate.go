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
	"reflect"
	"regexp"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/sandboxclass"
	"github.com/intutic/agent-idp/pkg/sandboxserver"
	"github.com/intutic/agent-idp/pkg/substrate"
	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
)

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=sandboxservices,verbs=update;patch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=sandboxservices/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;patch

// substrateActorsFinalizer holds a service on a sandbox class until its actors and templates in
// Agent Substrate are gone: nothing else deletes them.
const substrateActorsFinalizer = "platform.agentidp.io/substrate-actors"

// atespaceEditor is the role a service's server holds on its namespace's atespace.
const atespaceEditor = "editor"

// substrateReconcileTimeout bounds one reconcile's calls to Substrate's API: a hung ate-api must
// not stall every SandboxService behind it.
const substrateReconcileTimeout = time.Minute

// SubstrateRelayOptions locate the operator's relay for servers on a sandbox class.
type SubstrateRelayOptions struct {
	URL, Namespace string
	Port           int32
}

// digestPinned matches an image reference pinned by digest.
var digestPinned = regexp.MustCompile(`@sha256:[a-f0-9]{64}$`)

// serviceClass is the SandboxClass ss names, Ready here, or why the service cannot use it (nil,
// nil for a service naming none).
func serviceClass(ctx context.Context, c client.Reader, ss *platformv1beta1.SandboxService) (*platformv1beta1.SandboxClass, *sandboxclass.Problem, error) {
	if ss.Spec.ClassName == "" {
		return nil, nil, nil
	}
	class := &platformv1beta1.SandboxClass{}
	if err := c.Get(ctx, client.ObjectKey{Name: ss.Spec.ClassName}, class); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, &sandboxclass.Problem{Reason: sandboxclass.ReasonNotFound, Message: "SandboxClass " + ss.Spec.ClassName + " does not exist"}, nil
		}
		return nil, nil, err
	}
	if class.Spec.Provider != platformv1beta1.SandboxProviderSubstrate && class.Spec.Provider != platformv1beta1.SandboxProviderAgentSandbox &&
		class.Spec.Provider != platformv1beta1.SandboxProviderExternal {
		return nil, &sandboxclass.Problem{Reason: sandboxclass.ReasonProviderMismatch,
			Message: fmt.Sprintf("SandboxClass %s names provider %q, which sandbox services do not run on", class.Name, class.Spec.Provider)}, nil
	}
	if p := sandboxclass.Ready(class); p != nil {
		return nil, p, nil
	}
	return class, nil, nil
}

// onSubstrate reports whether ss's sandboxes are Agent Substrate actors: it names a class whose
// provider is substrate. A class that is gone counts as not.
func onSubstrate(ctx context.Context, c client.Reader, ss *platformv1beta1.SandboxService) (bool, error) {
	if ss.Spec.ClassName == "" {
		return false, nil
	}
	class := &platformv1beta1.SandboxClass{}
	if err := c.Get(ctx, client.ObjectKey{Name: ss.Spec.ClassName}, class); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return class.Spec.Provider == platformv1beta1.SandboxProviderSubstrate, nil
}

// serverPrincipal is ate-api's principal for a service's server (its service-account token).
func serverPrincipal(ss *platformv1beta1.SandboxService) string {
	return "user:system:serviceaccount:" + ss.Namespace + ":" + sandboxserver.ServerName(ss.Name)
}

// substrateOptions readies ss's sandbox class: the class's WorkerPool from the Workspace, the
// atespace and the server's role in it, and the service's ActorTemplate. It answers the server's
// render options, or why the service cannot serve yet.
func (r *SandboxServiceReconciler) substrateOptions(ctx context.Context, ss *platformv1beta1.SandboxService,
	class *platformv1beta1.SandboxClass) (*sandboxserver.SubstrateOptions, string, string, error) {
	if r.Substrate == nil || r.Relay.URL == "" {
		return nil, reasonSandboxServiceNotConfigured, "this operator runs without Agent Substrate's API or its relay (chart value kagent.substrateSandboxes)", nil
	}
	if r.SubstrateExecImage == "" {
		return nil, reasonSandboxServiceNotConfigured, "this operator runs without a digest-pinned exec image for actors (chart value sandboxService.substrateExecImage)", nil
	}
	// What an actor cannot honour. These were CEL rules on any className until a service could
	// name an agent-sandbox class too; CEL cannot read the class's provider.
	switch {
	case ss.Spec.CodeMode || len(ss.Spec.EgressCIDRs) > 0:
		return nil, reasonSandboxServiceInvalid, fmt.Sprintf("SandboxClass %s runs Agent Substrate actors: codeMode and egressCIDRs are not available (an actor opens no raw TCP, and its egress is by hostname)", class.Name), nil
	case ss.Spec.Runtime != "" && ss.Spec.Runtime != "gvisor":
		return nil, reasonSandboxServiceInvalid, fmt.Sprintf("SandboxClass %s picks the sandboxes' runtime: leave runtime at its default (gvisor)", class.Name), nil
	case !digestPinned.MatchString(ss.Spec.Image):
		return nil, reasonSandboxServiceInvalid, fmt.Sprintf("SandboxClass %s runs Agent Substrate, which runs only images pinned by digest (image@sha256:...)", class.Name), nil
	}
	pool := substrate.ClassPoolName(r.Kagent.workerPool(), class.Name)
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(substrate.WorkerPoolGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ss.Namespace, Name: pool}, live); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, reasonSandboxServiceStarting, fmt.Sprintf("waiting for WorkerPool %s: the namespace's Workspace makes it", pool), nil
		}
		return nil, "", "", err
	}
	if err := r.allowAPIAccess(ctx, ss.Namespace); err != nil {
		return nil, "", "", err
	}
	ctx, cancel := context.WithTimeout(ctx, substrateReconcileTimeout)
	defer cancel()
	if err := substrate.EnsureAtespace(ctx, r.Substrate, ss.Namespace); err != nil {
		return nil, "", "", fmt.Errorf("creating atespace %s: %w", ss.Namespace, err)
	}
	if err := substrate.SetAtespaceMember(ctx, r.Substrate, ss.Namespace, atespaceEditor, serverPrincipal(ss), true); err != nil {
		return nil, "", "", fmt.Errorf("granting the server atespace %s: %w", ss.Namespace, err)
	}
	token := &corev1.Secret{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ss.Namespace, Name: sandboxserver.TokenSecretName(ss.Name)}, token); err != nil {
		return nil, "", "", err
	}
	tmpl := sandboxserver.BuildActorTemplate(sandboxserver.ActorTemplateInputs{
		Namespace: ss.Namespace, Service: ss.Name, Image: ss.Spec.Image, ExecImage: r.SubstrateExecImage,
		Token: string(token.Data[sandboxserver.TokenKey]), WorkerPool: pool, Resources: ss.Spec.Resources,
		SnapshotLocation: class.Spec.Substrate.SnapshotLocation,
	})
	if tmpl.GetSnapshotConfig().GetStorageLocation() != "" {
		// Substrate refuses a per-template location unless the caller allows preview fields.
		ctx = metadata.AppendToOutgoingContext(ctx, "ate-preview-allowed", "true")
	}
	if _, err := r.Substrate.CreateActorTemplate(ctx, &ateapipb.CreateActorTemplateRequest{ActorTemplate: tmpl}); err != nil && status.Code(err) != codes.AlreadyExists {
		if status.Code(err) == codes.InvalidArgument {
			return nil, reasonSandboxServiceInvalid, "Agent Substrate refused the sandboxes' template: " + status.Convert(err).Message(), nil
		}
		return nil, "", "", fmt.Errorf("creating ActorTemplate %s: %w", tmpl.GetMetadata().GetName(), err)
	}
	opts := &sandboxserver.SubstrateOptions{Template: tmpl.GetMetadata().GetName(), RelayURL: r.Relay.URL,
		RelayNamespace: r.Relay.Namespace, RelayPort: r.Relay.Port}
	if ss.Spec.Native != nil {
		// A Native server makes a template per image a caller names, from the same inputs.
		opts.Native = &sandboxserver.NativeActorsConfig{ExecImage: r.SubstrateExecImage, WorkerPool: pool,
			SnapshotLocation: class.Spec.Substrate.SnapshotLocation}
	}
	return opts, "", "", nil
}

// allowAPIAccess labels namespace so its pods pass ate-system's NetworkPolicy to ate-api.
func (r *SandboxServiceReconciler) allowAPIAccess(ctx context.Context, namespace string) error {
	ns := &corev1.Namespace{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: namespace}, ns); err != nil {
		return err
	}
	if ns.Labels[substrate.APIAccessLabel] == "true" {
		return nil
	}
	patch := client.MergeFrom(ns.DeepCopy())
	if ns.Labels == nil {
		ns.Labels = map[string]string{}
	}
	ns.Labels[substrate.APIAccessLabel] = "true"
	return r.Client.Patch(ctx, ns, patch)
}

// pruneTemplates deletes ss's templates other than current that no actor of it still uses (an
// actor keeps its template until it is deleted).
func (r *SandboxServiceReconciler) pruneTemplates(ctx context.Context, ss *platformv1beta1.SandboxService, current string) error {
	ctx, cancel := context.WithTimeout(ctx, substrateReconcileTimeout)
	defer cancel()
	templates, err := r.serviceTemplates(ctx, ss)
	if err != nil || len(templates) <= 1 {
		return err
	}
	actors, err := sandboxserver.ServiceActors(ctx, r.Substrate, ss.Namespace, ss.Name)
	if err != nil {
		return err
	}
	used := map[string]bool{current: true}
	for _, a := range actors {
		used[a.GetActorTemplate().GetName()] = true
	}
	for _, t := range templates {
		if name := t.GetMetadata().GetName(); !used[name] {
			if _, err := r.Substrate.DeleteActorTemplate(ctx, &ateapipb.DeleteActorTemplateRequest{
				ActorTemplate: &ateapipb.ObjectRef{Atespace: ss.Namespace, Name: name}}); err != nil && status.Code(err) != codes.NotFound {
				return err
			}
		}
	}
	return nil
}

func (r *SandboxServiceReconciler) serviceTemplates(ctx context.Context, ss *platformv1beta1.SandboxService) ([]*ateapipb.ActorTemplate, error) {
	var out []*ateapipb.ActorTemplate
	token := ""
	for {
		resp, err := r.Substrate.ListActorTemplates(ctx, &ateapipb.ListActorTemplatesRequest{Atespace: ss.Namespace, Options: &ateapipb.ListOptions{PageToken: token}})
		if status.Code(err) == codes.NotFound {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for _, t := range resp.GetActorTemplates() {
			if owner, ok := sandboxserver.TemplateService(t.GetMetadata().GetName()); ok && owner == ss.Name {
				out = append(out, t)
			}
		}
		if token = resp.GetNextPageToken(); token == "" {
			return out, nil
		}
	}
}

// releaseSubstrate revokes a departing service's server's role (so it makes no more actors), then
// deletes its actors, then its templates, and answers whether all are gone.
func (r *SandboxServiceReconciler) releaseSubstrate(ctx context.Context, ss *platformv1beta1.SandboxService) (bool, error) {
	if r.Substrate == nil {
		return false, fmt.Errorf("SandboxService %s/%s holds Substrate actors, and this operator runs without Agent Substrate's API", ss.Namespace, ss.Name)
	}
	ctx, cancel := context.WithTimeout(ctx, substrateReconcileTimeout)
	defer cancel()
	if err := substrate.SetAtespaceMember(ctx, r.Substrate, ss.Namespace, atespaceEditor, serverPrincipal(ss), false); err != nil {
		return false, err
	}
	actors, err := sandboxserver.ServiceActors(ctx, r.Substrate, ss.Namespace, ss.Name)
	if err != nil && status.Code(err) != codes.NotFound {
		return false, err
	}
	for _, a := range actors {
		if _, err := r.Substrate.DeleteActor(ctx, &ateapipb.DeleteActorRequest{
			Actor: &ateapipb.ObjectRef{Atespace: ss.Namespace, Name: a.GetMetadata().GetName()}}); err != nil && status.Code(err) != codes.NotFound {
			return false, err
		}
	}
	if len(actors) > 0 {
		return false, nil // a template cannot go while an actor uses it; actors take a moment
	}
	templates, err := r.serviceTemplates(ctx, ss)
	if err != nil {
		return false, err
	}
	for _, t := range templates {
		if _, err := r.Substrate.DeleteActorTemplate(ctx, &ateapipb.DeleteActorTemplateRequest{
			ActorTemplate: &ateapipb.ObjectRef{Atespace: ss.Namespace, Name: t.GetMetadata().GetName()}}); err != nil && status.Code(err) != codes.NotFound {
			return false, err
		}
	}
	return true, nil
}

// finalizeSubstrate keeps the finalizer on a service on a sandbox class while it lives, and
// removes it once releaseSubstrate is done. It answers whether reconciling should stop here.
func (r *SandboxServiceReconciler) finalizeSubstrate(ctx context.Context, ss *platformv1beta1.SandboxService) (bool, error) {
	if ss.DeletionTimestamp.IsZero() {
		// Without Substrate's API the service never got actors, and nothing could release them.
		if r.Substrate == nil || controllerutil.ContainsFinalizer(ss, substrateActorsFinalizer) {
			return false, nil
		}
		if sub, err := onSubstrate(ctx, r.Client, ss); err != nil || !sub {
			return false, err
		}
		controllerutil.AddFinalizer(ss, substrateActorsFinalizer)
		return false, r.Client.Update(ctx, ss)
	}
	if !controllerutil.ContainsFinalizer(ss, substrateActorsFinalizer) {
		return true, nil
	}
	done, err := r.releaseSubstrate(ctx, ss)
	if err != nil || !done {
		return true, err
	}
	controllerutil.RemoveFinalizer(ss, substrateActorsFinalizer)
	return true, client.IgnoreNotFound(r.Client.Update(ctx, ss))
}

// substrateActive counts ss's sandboxes, suspended ones included.
func (r *SandboxServiceReconciler) substrateActive(ctx context.Context, ss *platformv1beta1.SandboxService) (int32, error) {
	actors, err := sandboxserver.ServiceActors(ctx, r.Substrate, ss.Namespace, ss.Name)
	if status.Code(err) == codes.NotFound {
		return 0, nil
	}
	return int32(len(actors)), err
}

// isNil is whether obj is nil, a typed nil pointer included.
func isNil(obj client.Object) bool {
	if obj == nil {
		return true
	}
	v := reflect.ValueOf(obj)
	return v.Kind() == reflect.Pointer && v.IsNil()
}
