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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/sessionrouter"
)

// GatewayExtProcPushStore is the session router's sessionrouter.PushStore: a conversation's (or
// an agent's) push callbacks in a Secret it owns, so they go with it, and the tasks that have
// any in its push-tasks annotation, which is how the delivering replica finds them again.
type GatewayExtProcPushStore struct {
	Client client.Client
}

var _ sessionrouter.PushStore = (*GatewayExtProcPushStore)(nil)

func pushSecretName(s sessionrouter.PushScope) string {
	if s.Session != "" {
		return "agentidp-push-" + s.Session
	}
	return "agentidp-push-agent-" + s.Agent
}

func pushKey(taskID, id string) string {
	sum := sha256.Sum256([]byte(taskID + "\x00" + id))
	return hex.EncodeToString(sum[:10])
}

// owner is the object a scope's callbacks belong to.
func (s *GatewayExtProcPushStore) owner(ctx context.Context, scope sessionrouter.PushScope) (client.Object, error) {
	var obj client.Object = &platformv1beta1.ManagedAgent{}
	name := scope.Agent
	if scope.Session != "" {
		obj, name = &platformv1beta1.AgentSession{}, scope.Session
	}
	return obj, s.Client.Get(ctx, client.ObjectKey{Namespace: scope.Namespace, Name: name}, obj)
}

func (s *GatewayExtProcPushStore) secret(ctx context.Context, scope sessionrouter.PushScope) (*corev1.Secret, error) {
	sec := &corev1.Secret{}
	err := s.Client.Get(ctx, client.ObjectKey{Namespace: scope.Namespace, Name: pushSecretName(scope)}, sec)
	return sec, err
}

// Put implements sessionrouter.PushStore.
func (s *GatewayExtProcPushStore) Put(ctx context.Context, scope sessionrouter.PushScope, cfg sessionrouter.PushConfig) error {
	owner, err := s.owner(ctx, scope)
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(cfg)
	for range 3 {
		sec, err := s.secret(ctx, scope)
		switch {
		case apierrors.IsNotFound(err):
			sec = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: pushSecretName(scope), Namespace: scope.Namespace,
				Labels: map[string]string{platformv1beta1.LabelManaged: "true"}}, Data: map[string][]byte{pushKey(cfg.TaskID, cfg.ID): raw}}
			if err := controllerutil.SetOwnerReference(owner, sec, s.Client.Scheme()); err != nil {
				return err
			}
			err = s.Client.Create(ctx, sec)
			if apierrors.IsAlreadyExists(err) {
				continue
			}
			if err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			if sec.Data == nil {
				sec.Data = map[string][]byte{}
			}
			sec.Data[pushKey(cfg.TaskID, cfg.ID)] = raw
			if err := s.Client.Update(ctx, sec); apierrors.IsConflict(err) {
				continue
			} else if err != nil {
				return err
			}
		}
		return s.markTask(ctx, owner, cfg.TaskID, true)
	}
	return apierrors.NewConflict(corev1.Resource("secrets"), pushSecretName(scope), nil)
}

// List implements sessionrouter.PushStore.
func (s *GatewayExtProcPushStore) List(ctx context.Context, scope sessionrouter.PushScope, taskID string) ([]sessionrouter.PushConfig, error) {
	sec, err := s.secret(ctx, scope)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []sessionrouter.PushConfig
	for _, raw := range sec.Data {
		var c sessionrouter.PushConfig
		if json.Unmarshal(raw, &c) == nil && c.TaskID == taskID {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b sessionrouter.PushConfig) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// Delete implements sessionrouter.PushStore.
func (s *GatewayExtProcPushStore) Delete(ctx context.Context, scope sessionrouter.PushScope, taskID, id string) (bool, error) {
	return s.remove(ctx, scope, taskID, func(c sessionrouter.PushConfig) bool { return c.ID == id })
}

// Done implements sessionrouter.PushStore.
func (s *GatewayExtProcPushStore) Done(ctx context.Context, scope sessionrouter.PushScope, taskID string) error {
	_, err := s.remove(ctx, scope, taskID, func(sessionrouter.PushConfig) bool { return true })
	return err
}

// remove drops the task's callbacks that match, the Secret once it holds none, and the task from
// the owner's annotation once it has none.
func (s *GatewayExtProcPushStore) remove(ctx context.Context, scope sessionrouter.PushScope, taskID string, match func(sessionrouter.PushConfig) bool) (bool, error) {
	for range 3 {
		sec, err := s.secret(ctx, scope)
		if apierrors.IsNotFound(err) {
			return false, s.unmark(ctx, scope, taskID)
		}
		if err != nil {
			return false, err
		}
		removed, left := false, false
		for k, raw := range sec.Data {
			var c sessionrouter.PushConfig
			if json.Unmarshal(raw, &c) != nil || c.TaskID != taskID {
				continue
			}
			if match(c) {
				delete(sec.Data, k)
				removed = true
			} else {
				left = true
			}
		}
		if !removed {
			return false, nil
		}
		if len(sec.Data) == 0 {
			err = client.IgnoreNotFound(s.Client.Delete(ctx, sec, client.Preconditions{ResourceVersion: &sec.ResourceVersion}))
		} else {
			err = s.Client.Update(ctx, sec)
		}
		if apierrors.IsConflict(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !left {
			return true, s.unmark(ctx, scope, taskID)
		}
		return true, nil
	}
	return false, apierrors.NewConflict(corev1.Resource("secrets"), pushSecretName(scope), nil)
}

func (s *GatewayExtProcPushStore) unmark(ctx context.Context, scope sessionrouter.PushScope, taskID string) error {
	owner, err := s.owner(ctx, scope)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.markTask(ctx, owner, taskID, false)
}

func pushTasks(obj client.Object) []string {
	var ids []string
	if raw := obj.GetAnnotations()[platformv1beta1.AnnotationPushTasks]; raw != "" {
		_ = json.Unmarshal([]byte(raw), &ids)
	}
	return ids
}

// markTask adds taskID to (or removes it from) owner's push-tasks annotation, a metadata-only
// merge patch conditional on the version read.
func (s *GatewayExtProcPushStore) markTask(ctx context.Context, owner client.Object, taskID string, add bool) error {
	for range 5 {
		ids := pushTasks(owner)
		i := slices.Index(ids, taskID)
		switch {
		case add && i < 0:
			ids = append(ids, taskID)
		case !add && i >= 0:
			ids = slices.Delete(ids, i, i+1)
		default:
			return nil
		}
		var value any
		if len(ids) > 0 {
			raw, _ := json.Marshal(ids)
			value = string(raw)
		}
		patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": owner.GetResourceVersion(),
			"annotations": map[string]any{platformv1beta1.AnnotationPushTasks: value}}})
		err := s.Client.Patch(ctx, owner, client.RawPatch(types.MergePatchType, patch))
		if !apierrors.IsConflict(err) {
			return client.IgnoreNotFound(err)
		}
		if err := s.Client.Get(ctx, client.ObjectKeyFromObject(owner), owner); err != nil {
			return client.IgnoreNotFound(err)
		}
	}
	return apierrors.NewConflict(platformv1beta1.GroupVersion.WithResource("agentsessions").GroupResource(), owner.GetName(), nil)
}

// Pending implements sessionrouter.PushStore.
func (s *GatewayExtProcPushStore) Pending(ctx context.Context) ([]sessionrouter.PushTask, error) {
	var out []sessionrouter.PushTask
	var sessions platformv1beta1.AgentSessionList
	if err := s.Client.List(ctx, &sessions); err != nil {
		return nil, err
	}
	for i := range sessions.Items {
		as := &sessions.Items[i]
		for _, id := range pushTasks(as) {
			out = append(out, sessionrouter.PushTask{Scope: sessionrouter.PushScope{Namespace: as.Namespace, Agent: as.Spec.AgentRef, Session: as.Name}, TaskID: id})
		}
	}
	var agents platformv1beta1.ManagedAgentList
	if err := s.Client.List(ctx, &agents); err != nil {
		return nil, err
	}
	for i := range agents.Items {
		ma := &agents.Items[i]
		for _, id := range pushTasks(ma) {
			out = append(out, sessionrouter.PushTask{Scope: sessionrouter.PushScope{Namespace: ma.Namespace, Agent: ma.Name}, TaskID: id})
		}
	}
	return out, nil
}
