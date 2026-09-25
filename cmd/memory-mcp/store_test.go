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

package main

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/guardrails"
	"github.com/intutic/agent-idp/pkg/guardrails/intuticshim"
	"k8s.io/utils/ptr"
)

func init() {
	// Matches this binary's own main() registration exactly — this file's tests exercise
	// applyDLP against the REAL intutic provider (pure, in-process — see that type's own
	// Evaluate doc), not a fake, since there is nothing here worth faking: Evaluate makes
	// no network call this test would need to stub out.
	guardrails.Register(intuticshim.ProviderName, func() guardrails.Provider { return &intuticshim.Intutic{} })
}

func newFakeK8sClient(t *testing.T, objs ...runtime.Object) *memoryStore {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := platformv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding scheme: %v", err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
	return &memoryStore{client: c, conns: map[string]*bindingConn{}}
}

func TestApplyDLP_BypassesWhenNoSecretsConfigured(t *testing.T) {
	gp := &platformv1beta1.GuardrailPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "no-secrets", Namespace: "ns"},
		Spec:       platformv1beta1.GuardrailPolicySpec{Provider: intuticshim.ProviderName},
	}
	s := newFakeK8sClient(t, gp)

	out, err := s.applyDLP(context.Background(), "ns", "no-secrets", []byte("nothing sensitive here"))
	if err != nil {
		t.Fatalf("applyDLP: %v", err)
	}
	if string(out) != "nothing sensitive here" {
		t.Errorf("applyDLP = %q, want the payload unchanged", out)
	}
}

func TestApplyDLP_RedactsOnMatch(t *testing.T) {
	gp := &platformv1beta1.GuardrailPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "redact", Namespace: "ns"},
		Spec: platformv1beta1.GuardrailPolicySpec{
			Provider: intuticshim.ProviderName,
			DLP:      platformv1beta1.GuardrailDLPSpec{Secrets: ptr.To(true), Action: "redact"},
		},
	}
	s := newFakeK8sClient(t, gp)

	out, err := s.applyDLP(context.Background(), "ns", "redact", []byte("my key is AKIAIOSFODNN7EXAMPLE"))
	if err != nil {
		t.Fatalf("applyDLP: %v", err)
	}
	if strings.Contains(string(out), "AKIAIOSFODNN7EXAMPLE") {
		t.Errorf("applyDLP = %q, want the secret redacted", out)
	}
}

func TestApplyDLP_BlocksOnMatchWhenConfiguredToBlock(t *testing.T) {
	gp := &platformv1beta1.GuardrailPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "block", Namespace: "ns"},
		Spec: platformv1beta1.GuardrailPolicySpec{
			Provider: intuticshim.ProviderName,
			DLP:      platformv1beta1.GuardrailDLPSpec{Secrets: ptr.To(true), Action: "block"},
		},
	}
	s := newFakeK8sClient(t, gp)

	_, err := s.applyDLP(context.Background(), "ns", "block", []byte("my key is AKIAIOSFODNN7EXAMPLE"))
	if err == nil {
		t.Fatal("applyDLP with dlp.action=block over a secret match = nil error, want a block error")
	}
}

func TestApplyDLP_MissingPolicyIsAnError(t *testing.T) {
	s := newFakeK8sClient(t)
	_, err := s.applyDLP(context.Background(), "ns", "does-not-exist", []byte("hello"))
	if err == nil {
		t.Fatal("applyDLP against a dangling policyRef = nil error, want an error")
	}
}

func TestResolve_RejectsAnUnprovisionedBinding(t *testing.T) {
	mb := &platformv1beta1.MemoryBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns"},
		Spec:       platformv1beta1.MemoryBindingSpec{AgentRef: "a", MemoryClassRef: "c", Scope: platformv1beta1.MemoryScopeSession},
	}
	s := newFakeK8sClient(t, mb)

	_, _, err := s.resolve(context.Background(), "ns", "b")
	if err == nil {
		t.Fatal("resolve() against a not-yet-provisioned binding = nil error, want an error")
	}
}

func TestResolve_RejectsAnUnexpectedCollectionValue(t *testing.T) {
	mb := &platformv1beta1.MemoryBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns"},
		Spec:       platformv1beta1.MemoryBindingSpec{AgentRef: "a", MemoryClassRef: "c", Scope: platformv1beta1.MemoryScopeSession},
		Status: platformv1beta1.MemoryBindingStatus{
			Collection:       "mb_ns_b; DROP SCHEMA public CASCADE;--",
			CredentialSecret: "b-memory",
		},
	}
	s := newFakeK8sClient(t, mb)

	_, _, err := s.resolve(context.Background(), "ns", "b")
	if err == nil {
		t.Fatal("resolve() with an unexpected status.collection value = nil error, want it rejected before ever touching SQL")
	}
}

func TestResolve_MissingBindingIsAnError(t *testing.T) {
	s := newFakeK8sClient(t)
	_, _, err := s.resolve(context.Background(), "ns", "does-not-exist")
	if err == nil {
		t.Fatal("resolve() against a nonexistent MemoryBinding = nil error, want an error")
	}
}

// TestResolve_ReopensPoolWhenBindingRecreated covers the cache-invalidation bug found live
// re-running the M21 e2e gate: a MemoryBinding recreated under the same namespace/name must
// not be served from the pool opened for its deleted predecessor (whose role was dropped).
func TestResolve_ReopensPoolWhenBindingRecreated(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := platformv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mb := &platformv1beta1.MemoryBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "notes", Namespace: "ns", UID: "current"},
		Status:     platformv1beta1.MemoryBindingStatus{Collection: "mb_abc", CredentialSecret: "notes-memory"},
	}
	// Port 1 on loopback refuses immediately, so reopening fails fast at Ping — which is all
	// this test needs to observe that a reopen was attempted instead of the stale pool reused.
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "notes-memory", Namespace: "ns"},
		Data:       map[string][]byte{"dsn": []byte("postgres://u:p@127.0.0.1:1/db?connect_timeout=1")},
	}
	store := &memoryStore{
		client: fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(mb, secret).Build(),
		conns:  map[string]*bindingConn{},
	}
	openStale := func(uid types.UID) *bindingConn {
		db, err := sql.Open("pgx", "postgres://u:p@127.0.0.1:1/db")
		if err != nil {
			t.Fatal(err)
		}
		return &bindingConn{backend: &pgvectorBackend{db: db, schema: "mb_abc"}, uid: uid}
	}

	same := openStale("current")
	store.conns["ns/notes"] = same
	_, got, err := store.resolve(context.Background(), "ns", "notes")
	if err != nil || got != same {
		t.Fatalf("same UID: want cached pool reused, got conn=%p err=%v", got, err)
	}

	store.conns["ns/notes"] = openStale("deleted-predecessor")
	if _, _, err := store.resolve(context.Background(), "ns", "notes"); err == nil {
		t.Fatal("different UID: want a reopen attempt (failing Ping here), got the stale pool")
	}
	if _, ok := store.conns["ns/notes"]; ok {
		t.Error("different UID: stale pool must be evicted")
	}
}
