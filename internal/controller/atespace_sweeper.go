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
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/intutic/agent-idp/pkg/substrate"
	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
)

// atespaceSweepEvery is how often the sweeper runs; an atespace younger than it is never pruned,
// so one made for a namespace still being created is safe.
const atespaceSweepEvery = 10 * time.Minute

// AtespaceSweeper deletes the Agent Substrate atespaces of namespaces that no longer exist. kagent
// makes one per namespace that runs an agent, and so does a SandboxService on a sandbox class, but
// nothing deletes them. An atespace that still holds actors or templates is left and logged: its
// namespace is gone, so they are orphans for the admin to look at.
type AtespaceSweeper struct {
	Client client.Client
	API    ateapipb.ControlClient
}

// NeedLeaderElection is true: one replica sweeps.
func (s *AtespaceSweeper) NeedLeaderElection() bool { return true }

// Start sweeps a minute after start, then every atespaceSweepEvery, until ctx ends.
func (s *AtespaceSweeper) Start(ctx context.Context) error {
	t := time.NewTimer(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			s.sweep(ctx)
			t.Reset(atespaceSweepEvery)
		}
	}
}

func (s *AtespaceSweeper) sweep(ctx context.Context) {
	log := logf.FromContext(ctx).WithName("atespace-sweeper")
	namespaces := &corev1.NamespaceList{}
	if err := s.Client.List(ctx, namespaces); err != nil {
		log.Error(err, "Could not list Namespaces")
		return
	}
	live := map[string]bool{}
	for _, ns := range namespaces.Items {
		live[ns.Name] = true
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	pruned, busy, err := substrate.PruneAtespaces(ctx, s.API, func(n string) bool { return live[n] }, atespaceSweepEvery)
	if len(pruned) > 0 {
		log.Info("Deleted atespaces of deleted namespaces", "atespaces", pruned)
	}
	if len(busy) > 0 {
		log.Info("Kept atespaces of deleted namespaces that still hold actors or templates", "atespaces", busy)
	}
	if err != nil {
		log.Error(err, "Could not sweep atespaces")
	}
}
