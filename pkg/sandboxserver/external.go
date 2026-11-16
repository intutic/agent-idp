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

package sandboxserver

import (
	"context"
	"fmt"
	"maps"
	"net"
	"net/http"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/sandboxexec"
)

// A Native service on an external SandboxClass keeps each sandbox as an object of the provider's
// sandbox kind (docs/spec/sandbox-provider-contract.md): the class template's spec plus
// spec.sandbox, which the provider turns into an isolated machine serving the exec daemon at
// status.address. The server deletes an object after its TTL of no use (annotationExpires); the
// provider times nothing out.

// ExternalConfig is what the server makes each external sandbox from (SANDBOX_EXTERNAL).
type ExternalConfig struct {
	// APIVersion and Kind are the provider's sandbox kind, at its contract version.
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	// Spec is the class template's spec.template.spec.
	Spec map[string]any `json:"spec,omitempty"`
	// ExecImage is the platform's exec daemon image, for the provider to run.
	ExecImage string `json:"execImage"`
	// TokenSecretName is the Secret (key "token") the daemon accepts.
	TokenSecretName string `json:"tokenSecretName"`
	// PodLabels are the labels every pod the provider makes must carry.
	PodLabels map[string]string `json:"podLabels"`
	// User is NonRoot or Root; Resources the service's spec.resources.
	User      string         `json:"user,omitempty"`
	Resources map[string]any `json:"resources,omitempty"`
}

// GVK is the sandbox kind.
func (c *ExternalConfig) GVK() schema.GroupVersionKind {
	return schema.FromAPIVersionAndKind(c.APIVersion, c.Kind)
}

// annotationExpires is when an external sandbox goes unless used again (RFC 3339).
const annotationExpires = "platform.agentidp.io/expires-at"

// nativeKind is the kind a Native sandbox is kept as.
func (s *Server) nativeKind() schema.GroupVersionKind {
	if s.External != nil {
		return s.External.GVK()
	}
	return sandbox.SandboxGVK
}

// externalMake creates sandbox id as an object of the provider's sandbox kind.
func (s *Server) externalMake(ctx context.Context, id, image string, env map[string]string, ttl time.Duration) error {
	s.create.Lock()
	defer s.create.Unlock()
	gvk := s.External.GVK()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err := s.Kube.List(ctx, list, client.InNamespace(s.Namespace), client.MatchingLabels{LabelNativeSandbox: s.Service}); err != nil {
		return err
	}
	if len(list.Items) >= s.MaxSandboxes {
		return &httpError{http.StatusTooManyRequests, fmt.Sprintf("this sandbox service runs at most %d sandboxes", s.MaxSandboxes)}
	}
	spec := map[string]any{}
	maps.Copy(spec, s.External.Spec)
	sb := map[string]any{
		"tokenSecretName": s.External.TokenSecretName,
		"execImage":       s.External.ExecImage,
		"podLabels":       stringMap(s.External.PodLabels),
	}
	if image != "" && image != s.DefaultImage {
		sb["image"] = image
	}
	if len(env) > 0 {
		sb["env"] = stringMap(env)
	}
	if s.External.User != "" {
		sb["user"] = s.External.User
	}
	if len(s.External.Resources) > 0 {
		sb["resources"] = s.External.Resources
	}
	spec["sandbox"] = sb
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	obj.SetGroupVersionKind(gvk)
	name, _ := nativeName(id)
	obj.SetNamespace(s.Namespace)
	obj.SetName(name)
	obj.SetLabels(map[string]string{LabelNativeSandbox: s.Service})
	obj.SetAnnotations(map[string]string{AnnotationSandboxID: id, annotationTTL: strconv.Itoa(int(ttl.Seconds())),
		annotationExpires: s.now().Add(ttl).UTC().Format(time.RFC3339)})
	if err := s.Kube.Create(ctx, obj); err != nil {
		return err
	}
	s.mu.Lock()
	if s.bumped == nil {
		s.bumped = map[string]time.Time{}
	}
	s.bumped[name] = s.now()
	s.mu.Unlock()
	return nil
}

// awaitListening waits until the daemon at addr accepts a connection, or ctx ends.
func (s *Server) awaitListening(ctx context.Context, addr string) error {
	dial := s.Dial
	if dial == nil {
		var d net.Dialer
		dial = func(ctx context.Context, addr string) error {
			c, err := d.DialContext(ctx, "tcp", addr)
			if err == nil {
				_ = c.Close()
			}
			return err
		}
	}
	for {
		attempt, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := dial(attempt, addr)
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return &httpError{http.StatusServiceUnavailable, "the sandbox's exec daemon did not answer within " + readyWait.String() + ": " + err.Error()}
		case <-time.After(time.Second):
		}
	}
}

func joinDaemon(ip string) string { return net.JoinHostPort(ip, strconv.Itoa(sandboxexec.Port)) }

func stringMap(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// sandboxAddress is where sb's daemon answers, once it is ready; a non-empty failure is the
// provider's reason the sandbox cannot run.
func (s *Server) sandboxAddress(sb *unstructured.Unstructured) (addr string, failure string) {
	if s.External == nil {
		if ready, _ := sandbox.ClaimReady(sb); ready {
			if ips, _, _ := unstructured.NestedStringSlice(sb.Object, "status", "podIPs"); len(ips) > 0 && ips[0] != "" {
				return joinDaemon(ips[0]), ""
			}
		}
		return "", ""
	}
	failure, _, _ = unstructured.NestedString(sb.Object, "status", "failureMessage")
	if ready, _, _ := unstructured.NestedBool(sb.Object, "status", "ready"); ready {
		addr, _, _ = unstructured.NestedString(sb.Object, "status", "address")
	}
	return addr, failure
}

// sandboxReady reports whether sb is ready, and its image.
func (s *Server) sandboxReady(sb *unstructured.Unstructured) (bool, string) {
	if s.External == nil {
		ready, _ := sandbox.ClaimReady(sb)
		image := ""
		containers, _, _ := unstructured.NestedSlice(sb.Object, "spec", "podTemplate", "spec", "containers")
		for _, c := range containers {
			if cm, ok := c.(map[string]any); ok && cm["name"] == ContainerName {
				image, _ = cm["image"].(string)
			}
		}
		return ready, image
	}
	ready, _, _ := unstructured.NestedBool(sb.Object, "status", "ready")
	image, _, _ := unstructured.NestedString(sb.Object, "spec", "sandbox", "image")
	if image == "" {
		image = s.DefaultImage
	}
	return ready, image
}

// deadlinePatch moves sb's idle deadline to now plus ttl: the Sandbox's shutdown time, or an
// external sandbox's expiry annotation.
func (s *Server) deadlinePatch(at time.Time) client.Patch {
	ts := at.UTC().Format(time.RFC3339)
	if s.External != nil {
		return client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q}}}`, annotationExpires, ts))
	}
	return client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"spec":{"shutdownTime":%q}}`, ts))
}

// externalBootAllowance is how long an external sandbox may take to boot before the reaper counts
// it as failed: an emulated VM boots in minutes.
const externalBootAllowance = 30 * time.Minute

// annotationReady marks an external sandbox whose daemon the server has reached; its expiry was
// reset then.
const annotationReady = "platform.agentidp.io/ready-at"

// markReachable records that sb's daemon answered: its idle TTL counts from now. Until then the
// sandbox is booting (a provider reports a machine ready once it runs, before its daemon starts).
func (s *Server) markReachable(ctx context.Context, sb *unstructured.Unstructured) {
	if sb.GetAnnotations()[annotationReady] != "" {
		return
	}
	secs, _ := strconv.Atoi(sb.GetAnnotations()[annotationTTL])
	now := s.now()
	patch := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q,%q:%q}}}`, annotationReady, now.UTC().Format(time.RFC3339),
		annotationExpires, now.Add(time.Duration(secs)*time.Second).UTC().Format(time.RFC3339))
	if err := s.Kube.Patch(ctx, sb, client.RawPatch(types.MergePatchType, patch)); err != nil {
		s.Log.Warn("marking the sandbox reachable", "sandbox", sb.GetName(), "err", err)
	}
}

// ReapExternal deletes the external sandboxes whose idle TTL has passed. The TTL counts from when the
// server first reaches a sandbox's daemon, not from its creation or from the provider's ready: a VM
// still booting its daemon is not deleted under its caller. One never reached goes after its TTL
// plus externalBootAllowance. A no-op off an external class.
func (s *Server) ReapExternal(ctx context.Context) error {
	if s.External == nil {
		return nil
	}
	gvk := s.External.GVK()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err := s.Kube.List(ctx, list, client.InNamespace(s.Namespace), client.MatchingLabels{LabelNativeSandbox: s.Service}); err != nil {
		return err
	}
	now := s.now()
	for i := range list.Items {
		sb := &list.Items[i]
		if sb.GetDeletionTimestamp() != nil {
			continue
		}
		ann := sb.GetAnnotations()
		secs, _ := strconv.Atoi(ann[annotationTTL])
		ttl := time.Duration(secs) * time.Second
		reached := ann[annotationReady] != ""
		var expired bool
		if reached {
			at, err := time.Parse(time.RFC3339, ann[annotationExpires])
			expired = err == nil && !now.Before(at)
		} else {
			expired = now.After(sb.GetCreationTimestamp().Add(ttl + externalBootAllowance))
		}
		if !expired {
			continue
		}
		if err := s.Kube.Delete(ctx, sb); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		s.forget(sb.GetName())
		s.Log.Info("sandbox expired", "sandbox", ann[AnnotationSandboxID], "reached", reached)
	}
	return nil
}
