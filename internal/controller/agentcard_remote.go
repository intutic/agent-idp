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
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/agentcard"
)

// An External agent's AgentCard carries what the agent's own card says (status.remote): its
// skills and the A2A versions it answers, read from the agent by the operator over the same
// TLS and credential the gateway uses.
const (
	conditionRemoteCardFetched = "RemoteCardFetched"
	reasonRemoteCardFetched    = "Fetched"
	reasonRemoteCardFailed     = "FetchFailed"
	// remoteCardRefreshInterval is how long a read card stands before it is read again; a
	// change to the agent's spec reads it at once.
	remoteCardRefreshInterval = 10 * time.Minute
	remoteCardTimeout         = 10 * time.Second
	remoteCardMaxBytes        = 1 << 20
)

// refreshRemote returns ma's remote card: prev while it is fresh (fetched is then false), else
// a new read. A failed read keeps prev — the last card the agent served stands until it serves
// another — and reports why.
func (r *AgentCardReconciler) refreshRemote(ctx context.Context, ma *platformv1beta1.ManagedAgent, prev *platformv1beta1.AgentCardRemote, now time.Time) (
	remote *platformv1beta1.AgentCardRemote, fetched bool, err error,
) {
	if prev != nil && prev.AgentGeneration == ma.Generation && prev.FetchedAt != nil && now.Sub(prev.FetchedAt.Time) < remoteCardRefreshInterval {
		return prev, false, nil
	}
	url := strings.TrimSuffix(ma.Spec.Harness.External.URL, "/") + "/.well-known/agent-card.json"
	doc, err := r.fetchRemoteCard(ctx, ma, url)
	if err != nil {
		return prev, true, err
	}
	parsed, err := agentcard.ParseRemote(doc)
	if err != nil {
		return prev, true, err
	}
	parsed.URL, parsed.AgentGeneration, parsed.FetchedAt = url, ma.Generation, &metav1.Time{Time: now}
	return &parsed, true, nil
}

func (r *AgentCardReconciler) fetchRemoteCard(ctx context.Context, ma *platformv1beta1.ManagedAgent, url string) ([]byte, error) {
	ext := ma.Spec.Harness.External
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	var bearer string
	if t := ext.TLS; t != nil {
		cfg.ServerName = t.SNI
		if ref := t.CASecretRef; ref != nil {
			ca, err := r.secretKey(ctx, ma.Namespace, ref.Name, "ca.crt")
			if err != nil {
				return nil, err
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(ca) {
				return nil, fmt.Errorf("the ca.crt of Secret %s/%s holds no PEM certificate", ma.Namespace, ref.Name)
			}
			cfg.RootCAs = pool
		}
	}
	if a := ext.Auth; a != nil {
		if ref := a.ClientCertificateSecretRef; ref != nil {
			crt, err := r.secretKey(ctx, ma.Namespace, ref.Name, corev1.TLSCertKey)
			if err != nil {
				return nil, err
			}
			key, err := r.secretKey(ctx, ma.Namespace, ref.Name, corev1.TLSPrivateKeyKey)
			if err != nil {
				return nil, err
			}
			pair, err := tls.X509KeyPair(crt, key)
			if err != nil {
				return nil, fmt.Errorf("the client certificate in Secret %s/%s: %w", ma.Namespace, ref.Name, err)
			}
			cfg.Certificates = []tls.Certificate{pair}
		}
		if ref := a.BearerTokenSecretRef; ref != nil {
			token, err := r.secretKey(ctx, ma.Namespace, ref.Name, ref.Key)
			if err != nil {
				return nil, err
			}
			bearer = strings.TrimSpace(string(token))
		}
	}

	ctx, cancel := context.WithTimeout(ctx, remoteCardTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	transport := &http.Transport{TLSClientConfig: cfg, Proxy: nil}
	defer transport.CloseIdleConnections()
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("reading %s: %s", url, resp.Status)
	}
	doc, err := io.ReadAll(io.LimitReader(resp.Body, remoteCardMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", url, err)
	}
	if len(doc) > remoteCardMaxBytes {
		return nil, fmt.Errorf("reading %s: the card is larger than %d bytes", url, remoteCardMaxBytes)
	}
	return doc, nil
}

func (r *AgentCardReconciler) secretKey(ctx context.Context, namespace, name, key string) ([]byte, error) {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret); err != nil {
		return nil, fmt.Errorf("reading Secret %s/%s: %w", namespace, name, err)
	}
	v := secret.Data[key]
	if len(v) == 0 {
		return nil, fmt.Errorf("the Secret %s/%s has no %s", namespace, name, key)
	}
	return v, nil
}
