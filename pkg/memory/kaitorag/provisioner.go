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

// Package kaitorag is the kaito-rag memory.Provisioner (row 2, M20c): one KAITO RAGEngine per
// MemoryBinding, in the binding's namespace, in the one shape KAITO v0.12.0 honours — no
// spec.compute (a CPU pod, no GPU node provisioning, which KAITO's Azure-only SKU list rules
// out everywhere else anyway) and a local embedder, BAAI/bge-small-en-v1.5. That model is the
// only one the released service actually loads: the controller and the service disagree on
// the environment variable names that would carry any other choice (kaito-project/kaito#2365,
// fix #2366 open), so MemoryClass admission refuses every other embedder for this provider and
// status.embedding is true by construction. The RAG service has no authentication, so a
// NetworkPolicy admits only memory-mcp and the operator to the engine.
//
// Unlike pgvector and Milvus the engine embeds: memory-mcp posts text to /index and queries
// /retrieve. The vectors live in the Qdrant the MemoryClass names ("vectorDBURL", one collection
// per binding's index), never in KAITO's default in-pod FAISS store: v0.12.0's hybrid retriever
// adds FAISS's L2 distance (larger is farther) to a BM25 bonus and keeps the highest scores, so a
// FAISS engine answers with the FARTHEST documents (verified live on GKE, 2026-09-26: "what does
// the llama eat" ranked the llama note last at every top-k). Qdrant's native hybrid search scores
// similarity the right way round. A RAGEngine takes minutes to become
// Ready (its image is 3.35 GB), so Provision returns memory.ErrProvisioning until KAITO
// reports ResourceReady and ServiceReady, and the binding reports Provisioned=False/Provisioning
// meanwhile. The engine is owned by the binding and goes with it; ReclaimPolicy Delete also
// deletes the binding's index (its Qdrant collection) through the engine before the engine goes.
package kaitorag

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
	"github.com/intutic/agent-idp/pkg/memory"
)

// RAGEngineGVK is KAITO's RAGEngine at its storage version.
var RAGEngineGVK = schema.GroupVersionKind{Group: "kaito.sh", Version: "v1beta1", Kind: "RAGEngine"}

const (
	// EmbeddingModel is the one local embedder KAITO v0.12.0 loads (see the package doc).
	EmbeddingModel = "BAAI/bge-small-en-v1.5"
	// EmbeddingDimension is bge-small's vector width.
	EmbeddingDimension = 384
	// ServicePort is the RAGEngine Service's port (KAITO maps it to the container's 5000).
	ServicePort = 80

	// Credential Secret keys memory-mcp reads for a kaito-rag binding.
	CredentialKeyURL   = "url"
	CredentialKeyIndex = "index"

	// qdrantPort is the Qdrant HTTP port engines reach the vector store on.
	qdrantPort = 6333
	// labelQdrant is the pod label of the Qdrant engines may reach (the chart's kaito-rag Qdrant).
	labelQdrant = "app"
	valueQdrant = "qdrant"

	// labelRAGEngineName is the label KAITO puts on an engine's pods (and its Service selects on);
	// the engine's Deployment carries no labels of its own and is named after the engine
	// (verified live on KAITO v0.12.0, GKE, 2026-09-26).
	labelRAGEngineName  = "kaito.sh/ragengine"
	fieldManager        = "agentidp-kaitorag"
	usageTimeout        = 10 * time.Second
	bytesPerRowEstimate = EmbeddingDimension*4 + 512
)

// Provisioner creates and reads RAGEngines through the Kubernetes API.
type Provisioner struct {
	Client client.Client
	// MemoryMCPNamespace is where memory-mcp runs — the namespace the engine's NetworkPolicy
	// admits (the operator runs there too).
	MemoryMCPNamespace string
	// HTTPClient reads the engine's document count for Usage and deletes its index; nil uses a
	// default.
	HTTPClient *http.Client
	// EngineURL overrides ServiceURL (tests reach a fake engine); nil uses ServiceURL.
	EngineURL func(mb *platformv1beta1.MemoryBinding) string
}

func (p *Provisioner) engineURL(mb *platformv1beta1.MemoryBinding) string {
	if p.EngineURL != nil {
		return p.EngineURL(mb)
	}
	return ServiceURL(mb)
}

var _ memory.Provisioner = (*Provisioner)(nil)

// EngineName is the RAGEngine (and its Service) for a binding.
func EngineName(mb *platformv1beta1.MemoryBinding) string { return "mb-" + mb.Name }

// IndexName is the engine index a binding's memories live in.
// It is also the binding's status.collection, so it keeps to the identifier alphabet memory-mcp
// accepts for every provider ([a-z0-9_], as Milvus collection names do; found live on GKE: a
// hyphenated index name was refused).
func IndexName(mb *platformv1beta1.MemoryBinding) string {
	return "mb_" + strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return '_'
	}, strings.ToLower(mb.Namespace+"_"+mb.Name))
}

// ServiceURL is the engine's in-cluster base URL.
func ServiceURL(mb *platformv1beta1.MemoryBinding) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", EngineName(mb), mb.Namespace, ServicePort)
}

// Provision applies the binding's RAGEngine and NetworkPolicy, then returns
// memory.ErrProvisioning until the engine is Ready.
func (p *Provisioner) Provision(ctx context.Context, class *platformv1beta1.MemoryClass, mb *platformv1beta1.MemoryBinding) (memory.ProvisionResult, error) {
	if endpoint := class.Spec.Parameters[platformv1beta1.MemoryParamEmbeddingEndpoint]; endpoint != "" {
		return memory.ProvisionResult{}, fmt.Errorf("kaito-rag embeds locally with %s; embeddingEndpoint %q cannot be honoured", EmbeddingModel, endpoint)
	}
	if model := class.Spec.Parameters[platformv1beta1.MemoryParamEmbeddingModel]; model != "" && model != EmbeddingModel {
		return memory.ProvisionResult{}, fmt.Errorf("kaito-rag v0.12.0 loads only %s; embeddingModel %q cannot be honoured", EmbeddingModel, model)
	}

	if class.Spec.Parameters[platformv1beta1.MemoryParamVectorDBURL] == "" {
		return memory.ProvisionResult{}, fmt.Errorf("kaito-rag needs the MemoryClass parameter %s (a Qdrant URL): "+
			"KAITO v0.12.0's FAISS store ranks farthest-first", platformv1beta1.MemoryParamVectorDBURL)
	}
	engine := p.buildEngine(class, mb)
	if err := p.apply(ctx, engine, mb); err != nil {
		return memory.ProvisionResult{}, fmt.Errorf("applying RAGEngine %s: %w", engine.GetName(), err)
	}
	if err := p.apply(ctx, p.buildNetworkPolicy(mb), mb); err != nil {
		return memory.ProvisionResult{}, fmt.Errorf("applying the engine's NetworkPolicy: %w", err)
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(RAGEngineGVK)
	if err := p.Client.Get(ctx, client.ObjectKeyFromObject(engine), live); err != nil {
		return memory.ProvisionResult{}, fmt.Errorf("reading RAGEngine %s: %w", engine.GetName(), err)
	}
	if reason := notReady(live); reason != "" {
		return memory.ProvisionResult{}, fmt.Errorf("%w: RAGEngine %s %s", memory.ErrProvisioning, engine.GetName(), reason)
	}
	if reason, err := p.deploymentNotAvailable(ctx, mb); err != nil {
		return memory.ProvisionResult{}, err
	} else if reason != "" {
		return memory.ProvisionResult{}, fmt.Errorf("%w: RAGEngine %s %s", memory.ErrProvisioning, engine.GetName(), reason)
	}

	embedding := &memory.Embedding{Model: EmbeddingModel, Dimension: EmbeddingDimension}
	credential := map[string][]byte{
		CredentialKeyURL:   []byte(ServiceURL(mb)),
		CredentialKeyIndex: []byte(IndexName(mb)),
	}
	// WithEmbedding records the model for status; no endpoint, so memory-mcp builds no embedder
	// of its own — the engine embeds.
	return memory.ProvisionResult{
		Collection: IndexName(mb),
		Credential: memory.WithEmbedding(credential, platformv1beta1.MemoryProviderKaitoRAG, embedding),
		Embedding:  embedding,
	}, nil
}

// Usage counts the index's documents through the engine's own listing endpoint.
func (p *Provisioner) Usage(ctx context.Context, _ *platformv1beta1.MemoryClass, mb *platformv1beta1.MemoryBinding) (memory.Usage, error) {
	ctx, cancel := context.WithTimeout(ctx, usageTimeout)
	defer cancel()
	total, err := DocumentCount(ctx, p.httpClient(), p.engineURL(mb), IndexName(mb))
	if err != nil {
		return memory.Usage{}, err
	}
	return memory.Usage{Vectors: total, Bytes: total * bytesPerRowEstimate}, nil
}

// Deprovision deletes the engine and its policy (the owner reference would too; this makes
// ReclaimPolicy Delete explicit and immediate).
func (p *Provisioner) Deprovision(ctx context.Context, _ *platformv1beta1.MemoryClass, mb *platformv1beta1.MemoryBinding) error {
	// The index is a Qdrant collection that outlives the engine: delete it through the engine
	// while the engine still runs. An engine that never became ready has no index to delete.
	if err := DeleteIndex(ctx, p.httpClient(), p.engineURL(mb), IndexName(mb)); err != nil {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(RAGEngineGVK)
		getErr := p.Client.Get(ctx, client.ObjectKey{Namespace: mb.Namespace, Name: EngineName(mb)}, live)
		if getErr == nil && notReady(live) == "" {
			return fmt.Errorf("deleting index %s: %w", IndexName(mb), err)
		}
	}
	engine := &unstructured.Unstructured{}
	engine.SetGroupVersionKind(RAGEngineGVK)
	engine.SetName(EngineName(mb))
	engine.SetNamespace(mb.Namespace)
	if err := p.Client.Delete(ctx, engine); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting RAGEngine %s: %w", engine.GetName(), err)
	}
	policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: EngineName(mb), Namespace: mb.Namespace}}
	if err := p.Client.Delete(ctx, policy); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting NetworkPolicy %s: %w", policy.Name, err)
	}
	return nil
}

// deploymentNotAvailable reports why the engine's pod is not serving yet ("" when it is):
// KAITO's conditions say the Deployment and Service exist, not that the 3.35 GB image has
// pulled and the embedding model has loaded — the Deployment's availability says that.
func (p *Provisioner) deploymentNotAvailable(ctx context.Context, mb *platformv1beta1.MemoryBinding) (string, error) {
	var deploy appsv1.Deployment
	if err := p.Client.Get(ctx, client.ObjectKey{Namespace: mb.Namespace, Name: EngineName(mb)}, &deploy); err != nil {
		if apierrors.IsNotFound(err) {
			return "has no Deployment yet", nil
		}
		return "", fmt.Errorf("reading the engine's Deployment: %w", err)
	}
	if deploy.Status.AvailableReplicas > 0 {
		return "", nil
	}
	return "pod is not available yet (pulling the image or loading the embedding model)", nil
}

func (p *Provisioner) buildEngine(class *platformv1beta1.MemoryClass, mb *platformv1beta1.MemoryBinding) *unstructured.Unstructured {
	spec := map[string]any{
		"embedding": map[string]any{"local": map[string]any{"modelID": EmbeddingModel}},
		"storage": map[string]any{"vectorDB": map[string]any{
			"engine": "qdrant", "url": class.Spec.Parameters[platformv1beta1.MemoryParamVectorDBURL],
		}},
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(RAGEngineGVK)
	u.SetName(EngineName(mb))
	u.SetNamespace(mb.Namespace)
	u.SetLabels(labels(mb))
	u.Object["spec"] = spec
	return u
}

// buildNetworkPolicy admits the engine's pods only from memory-mcp's namespace (memory-mcp, and
// the operator, which reads usage and deletes the index), and lets them out only to DNS, the
// class's Qdrant and HTTPS outside the cluster — the engine downloads its embedding model from
// Hugging Face at start. The egress half matters in a Workspace namespace, which the platform's
// baseline makes default-deny.
func (p *Provisioner) buildNetworkPolicy(mb *platformv1beta1.MemoryBinding) *networkingv1.NetworkPolicy {
	enginePort := intstr.FromInt32(5000)
	dns, qdrant, https := intstr.FromInt32(53), intstr.FromInt32(qdrantPort), intstr.FromInt32(443)
	udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: EngineName(mb), Namespace: mb.Namespace, Labels: labels(mb)},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{labelRAGEngineName: EngineName(mb)}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From: []networkingv1.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: p.MemoryMCPNamespace}},
				}},
				Ports: []networkingv1.NetworkPolicyPort{{Port: &enginePort}},
			}},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}}},
				{
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{},
						PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{labelQdrant: valueQdrant}},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &qdrant}},
				},
				{
					To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{
						CIDR: "0.0.0.0/0", Except: []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16"},
					}}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &https}},
				},
			},
		},
	}
}

func (p *Provisioner) apply(ctx context.Context, obj client.Object, owner *platformv1beta1.MemoryBinding) error {
	obj.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: platformv1beta1.GroupVersion.String(), Kind: "MemoryBinding", Name: owner.Name, UID: owner.UID,
		Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true),
	}})
	// Classic apply: unstructured objects have no ApplyConfiguration (see internal/controller/ssa.go).
	return p.Client.Patch(ctx, obj, client.Apply, //nolint:staticcheck // see the comment above
		client.FieldOwner(fieldManager), client.ForceOwnership)
}

// notReady returns why the engine is not serving yet ("" when it is): KAITO sets ResourceReady
// when the Deployment exists and ServiceReady when the Service does; the pod's own readiness
// shows as the Deployment's availability, which the engine's conditions do not carry, so the
// service must answer too.
func notReady(engine *unstructured.Unstructured) string {
	conditions, _, _ := unstructured.NestedSlice(engine.Object, "status", "conditions")
	ready := map[string]bool{}
	for _, c := range conditions {
		m, ok := c.(map[string]any)
		if !ok {
			continue
		}
		t, _ := m["type"].(string)
		s, _ := m["status"].(string)
		ready[t] = s == string(metav1.ConditionTrue)
	}
	var missing []string
	for _, t := range []string{"ResourceReady", "ServiceReady"} {
		if !ready[t] {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		return "is not " + strings.Join(missing, ", ")
	}
	return ""
}

func labels(mb *platformv1beta1.MemoryBinding) map[string]string {
	return map[string]string{"platform.agentidp.io/memory-binding": mb.Name}
}

func (p *Provisioner) httpClient() *http.Client {
	if p.HTTPClient != nil {
		return p.HTTPClient
	}
	return &http.Client{Timeout: usageTimeout}
}

// DocumentCount asks the engine how many documents an index holds; an index that does not
// exist yet (nothing written) counts zero.
func DocumentCount(ctx context.Context, hc *http.Client, base, index string) (int64, error) {
	u := fmt.Sprintf("%s/indexes/%s/documents?limit=1", strings.TrimSuffix(base, "/"), url.PathEscape(index))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("listing documents: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusNotFound {
		return 0, nil
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("listing documents: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var out struct {
		TotalItems int64 `json:"total_items"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return 0, fmt.Errorf("decoding the document listing: %w", err)
	}
	return out.TotalItems, nil
}

// DeleteIndex deletes an index (and its vectors in the engine's vector store); an index that
// does not exist is already gone.
func DeleteIndex(ctx context.Context, hc *http.Client, base, index string) error {
	u := fmt.Sprintf("%s/indexes/%s", strings.TrimSuffix(base, "/"), url.PathEscape(index))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode/100 == 2 {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("DELETE %s: %s: %s", u, resp.Status, strings.TrimSpace(string(body)))
}
