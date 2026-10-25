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
	"log"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/sessionrouter"
)

// sessionActiveTasks is the task ids an AgentSession's active-tasks annotation lists (none when
// it is missing or does not parse).
func sessionActiveTasks(s *platformv1beta1.AgentSession) []string {
	var ids []string
	if raw := s.Annotations[platformv1beta1.AnnotationActiveTasks]; raw != "" {
		_ = json.Unmarshal([]byte(raw), &ids)
	}
	return ids
}

// GatewayExtProcSessionTaskRecorder is the session router's sessionrouter.TaskObserver: it keeps
// the AgentSession's active-tasks annotation, adding a task the router saw running and dropping
// one it saw end. The patch is metadata-only and conditional on the resourceVersion read (two
// replicas may record one session at once); a failure is logged and never fails the request.
type GatewayExtProcSessionTaskRecorder struct {
	Client client.Client
}

// Observe implements sessionrouter.TaskObserver.
func (r *GatewayExtProcSessionTaskRecorder) Observe(ctx context.Context, namespace, session string, tasks []sessionrouter.TaskState) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for range 5 {
		s := &platformv1beta1.AgentSession{}
		if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: session}, s); err != nil {
			if !apierrors.IsNotFound(err) {
				log.Printf("sessionrouter: reading AgentSession %s/%s for its tasks: %v", namespace, session, err)
			}
			return
		}
		before := sessionActiveTasks(s)
		ids := slices.Clone(before)
		for _, t := range tasks {
			i := slices.Index(ids, t.ID)
			switch {
			case t.Ended() && i >= 0:
				ids = slices.Delete(ids, i, i+1)
			case !t.Ended() && i < 0:
				ids = append(ids, t.ID)
			}
		}
		if slices.Equal(ids, before) {
			return
		}
		var value any // null removes the annotation
		if len(ids) > 0 {
			raw, _ := json.Marshal(ids)
			value = string(raw)
		}
		patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{
			"resourceVersion": s.ResourceVersion,
			"annotations":     map[string]any{platformv1beta1.AnnotationActiveTasks: value},
		}})
		err := r.Client.Patch(ctx, s, client.RawPatch(types.MergePatchType, patch))
		if err == nil || apierrors.IsNotFound(err) {
			return
		}
		if !apierrors.IsConflict(err) {
			log.Printf("sessionrouter: recording the tasks of AgentSession %s/%s: %v", namespace, session, err)
			return
		}
	}
	log.Printf("sessionrouter: recording the tasks of AgentSession %s/%s: still conflicting after retries", namespace, session)
}

// GatewayExtProcTaskVerifier notices the tasks that ended with no one watching: every Interval it
// lists the sessions with active tasks and has Check (sessionrouter.Router.CheckTasks) ask each
// session's harness about them, which drops the ended ones through the recorder.
type GatewayExtProcTaskVerifier struct {
	Client   client.Client
	Check    func(ctx context.Context, namespace, agent, session string, ids []string)
	Interval time.Duration
}

// Run verifies until ctx ends.
func (v *GatewayExtProcTaskVerifier) Run(ctx context.Context) {
	interval := v.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			v.verify(ctx)
		}
	}
}

func (v *GatewayExtProcTaskVerifier) verify(ctx context.Context) {
	var sessions platformv1beta1.AgentSessionList
	if err := v.Client.List(ctx, &sessions); err != nil {
		log.Printf("sessionrouter: listing sessions to check their tasks: %v", err)
		return
	}
	for i := range sessions.Items {
		s := &sessions.Items[i]
		ids := sessionActiveTasks(s)
		if len(ids) == 0 {
			continue
		}
		checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		v.Check(checkCtx, s.Namespace, s.Spec.AgentRef, s.Name, ids)
		cancel()
	}
}
