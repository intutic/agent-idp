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
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// KarmadaConnection is the hub operator's client for the Karmada control plane (Fleet v2 F4),
// built from the karmada-apiserver kubeconfig in a Secret and rebuilt when the Secret changes.
// Nil, or a missing Secret, means the hub has no Karmada backend: Karmada FleetClusters then
// report BackendNotConfigured and are never chosen.
type KarmadaConnection struct {
	// Reader reads the Secret from the hub.
	Reader     client.Reader
	Scheme     *runtime.Scheme
	Namespace  string
	SecretName string

	mu      sync.Mutex
	cached  client.Client
	version string
}

// Client returns the Karmada client, or nil when no kubeconfig is configured.
func (k *KarmadaConnection) Client(ctx context.Context) (client.Client, error) {
	if k == nil || k.SecretName == "" {
		return nil, nil
	}
	secret := &corev1.Secret{}
	if err := k.Reader.Get(ctx, client.ObjectKey{Namespace: k.Namespace, Name: k.SecretName}, secret); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.cached != nil && k.version == secret.ResourceVersion {
		return k.cached, nil
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(secret.Data["kubeconfig"])
	if err != nil {
		return nil, fmt.Errorf("reading the Karmada kubeconfig in %s/%s: %w", k.Namespace, k.SecretName, err)
	}
	c, err := client.New(cfg, client.Options{Scheme: k.Scheme})
	if err != nil {
		return nil, fmt.Errorf("building the Karmada client: %w", err)
	}
	k.cached, k.version = c, secret.ResourceVersion
	return c, nil
}
