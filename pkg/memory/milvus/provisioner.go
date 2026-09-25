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

package milvus

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/memory"
)

// Credential Secret keys memory-mcp reads for a milvus binding.
const (
	CredentialKeyURI        = "uri"
	CredentialKeyUsername   = "username"
	CredentialKeyPassword   = "password"
	CredentialKeyCollection = "collection"
	CredentialKeyDatabase   = "database"
)

// connectTimeout bounds one provisioning call.
const connectTimeout = 60 * time.Second

// bytesPerRowOverhead is the payload and index allowance per row in Usage's size estimate,
// on top of the vector itself; Milvus reports no exact per-collection byte size over REST.
const bytesPerRowOverhead = 256

// Provisioner implements memory.Provisioner over Milvus's REST API: one collection, one
// role granting CollectionReadWrite on exactly that collection, one user holding the role.
type Provisioner struct {
	Client client.Client
}

var _ memory.Provisioner = (*Provisioner)(nil)

// Provision creates the binding's collection (dimension from the class), its role and user,
// and returns the user's credential with the embedding configuration.
func (p *Provisioner) Provision(ctx context.Context, class *platformv1beta1.MemoryClass, mb *platformv1beta1.MemoryBinding) (memory.ProvisionResult, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()

	admin, err := p.adminClient(ctx, class)
	if err != nil {
		return memory.ProvisionResult{}, err
	}
	embedding, err := memory.EmbeddingFromClass(ctx, p.Client, class)
	if err != nil {
		return memory.ProvisionResult{}, err
	}
	collection := CollectionName(mb)
	user, role := userName(mb), roleName(mb)
	password, err := randomPassword()
	if err != nil {
		return memory.ProvisionResult{}, fmt.Errorf("generating password: %w", err)
	}

	if err := admin.CreateCollection(ctx, collection, memory.Dimension(class)); err != nil {
		return memory.ProvisionResult{}, fmt.Errorf("creating collection %q: %w", collection, err)
	}
	if err := admin.EnsureUser(ctx, user, password, role, collection); err != nil {
		return memory.ProvisionResult{}, fmt.Errorf("provisioning user %q: %w", user, err)
	}

	credential := map[string][]byte{
		CredentialKeyURI:        []byte(uri(class)),
		CredentialKeyUsername:   []byte(user),
		CredentialKeyPassword:   []byte(password),
		CredentialKeyCollection: []byte(collection),
		CredentialKeyDatabase:   []byte(admin.database()),
	}
	return memory.ProvisionResult{
		Collection: collection,
		Credential: memory.WithEmbedding(credential, platformv1beta1.MemoryProviderMilvus, embedding),
		Embedding:  embedding,
	}, nil
}

// Usage counts the collection's rows; bytes are an estimate (vector width plus a fixed
// per-row allowance), since Milvus exposes no exact size over REST.
func (p *Provisioner) Usage(ctx context.Context, class *platformv1beta1.MemoryClass, mb *platformv1beta1.MemoryBinding) (memory.Usage, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	admin, err := p.adminClient(ctx, class)
	if err != nil {
		return memory.Usage{}, err
	}
	rows, err := admin.RowCount(ctx, CollectionName(mb))
	if err != nil {
		if isNotFound(err) {
			return memory.Usage{}, nil
		}
		return memory.Usage{}, err
	}
	return memory.Usage{Vectors: rows, Bytes: rows * (int64(memory.Dimension(class))*4 + bytesPerRowOverhead)}, nil
}

// Deprovision drops the user, role and collection.
func (p *Provisioner) Deprovision(ctx context.Context, class *platformv1beta1.MemoryClass, mb *platformv1beta1.MemoryBinding) error {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	admin, err := p.adminClient(ctx, class)
	if err != nil {
		return err
	}
	collection := CollectionName(mb)
	if err := admin.DropUser(ctx, userName(mb), roleName(mb), collection); err != nil {
		return fmt.Errorf("dropping user %q: %w", userName(mb), err)
	}
	if err := admin.DropCollection(ctx, collection); err != nil && !isNotFound(err) {
		return fmt.Errorf("dropping collection %q: %w", collection, err)
	}
	return nil
}

// adminClient builds the root client from the class's admin Secret (keys username/password).
func (p *Provisioner) adminClient(ctx context.Context, class *platformv1beta1.MemoryClass) (*Client, error) {
	ref := class.Spec.Provisioner.AdminSecretRef
	secret := &corev1.Secret{}
	if err := p.Client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("admin Secret %s/%s for MemoryClass %s not found", ref.Namespace, ref.Name, class.Name)
		}
		return nil, fmt.Errorf("reading admin Secret %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	username, password := string(secret.Data["username"]), string(secret.Data["password"])
	if username == "" || password == "" {
		return nil, fmt.Errorf("admin Secret %s/%s needs username and password keys", ref.Namespace, ref.Name)
	}
	return &Client{URI: uri(class), Username: username, Password: password, Database: class.Spec.Parameters[platformv1beta1.MemoryParamDatabase]}, nil
}

// uri is the REST base URL for the class's endpoint ("host:port" or a full http(s) URL).
func uri(class *platformv1beta1.MemoryClass) string {
	endpoint := class.Spec.Provisioner.Endpoint
	if strings.HasPrefix(endpoint, "http://") || strings.HasPrefix(endpoint, "https://") {
		return endpoint
	}
	return "http://" + endpoint
}

var unsafeChars = regexp.MustCompile(`[^a-z0-9_]`)

// CollectionName is the binding's collection: "mb_<namespace>_<name>" with anything Milvus
// would refuse in an identifier replaced by "_". Milvus identifiers must start with a letter
// or underscore and hold letters, digits and underscores.
func CollectionName(mb *platformv1beta1.MemoryBinding) string {
	return "mb_" + unsafeChars.ReplaceAllString(strings.ToLower(mb.Namespace+"_"+mb.Name), "_")
}

// userName and roleName are "mbu_"/"mbr_" plus 16 hex characters of the binding's
// namespace/name hash: Milvus caps user names at 32 characters (found live: a descriptive
// name was refused with code 1100), and the collection name already says whose they are.
func userName(mb *platformv1beta1.MemoryBinding) string { return "mbu_" + bindingHash(mb) }
func roleName(mb *platformv1beta1.MemoryBinding) string { return "mbr_" + bindingHash(mb) }

func bindingHash(mb *platformv1beta1.MemoryBinding) string {
	sum := sha256.Sum256([]byte(mb.Namespace + "/" + mb.Name))
	return hex.EncodeToString(sum[:8])
}

// randomPassword returns 32 hex characters plus the mixed-case/symbol Milvus's password
// policy asks for (6–256 characters; the hex alone satisfies it, the suffix keeps it robust
// to a stricter default).
func randomPassword() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "Mb" + hex.EncodeToString(buf) + "!", nil
}
