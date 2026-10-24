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
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// ApprovalsAPIPort is the plain-HTTP port ApprovalsAPIServer listens on — no TLS, matching
// guardian's own plain-HTTP posture (see pkg/guardrails/intuticshim's package doc: guardian
// holds no kubeconfig, D15, and mTLS is not currently enforced at the transport layer for
// any in-cluster hop this operator already has). Referenced by
// charts/agent-idp/templates/approvals/service.yaml and networkpolicy.yaml — kept in sync
// by hand, matching this codebase's existing convention for names/values shared between Go
// and chart templates (e.g. internal/controller.defaultSecretStoreRef).
const ApprovalsAPIPort = 8090

// approvalRequestDefaultTTLSeconds mirrors ApprovalPolicySpec's own struct-level default —
// used only when no ApprovalPolicy object resolves at all (structurally impossible via the
// normal path, since a request with no matching policy is rejected outright, see
// handleCreate) but kept as a defined constant rather than a bare literal for the one call
// site that needs it.
const approvalRequestDefaultTTLSeconds = 3600

// +kubebuilder:rbac:groups=platform.agentidp.io,resources=approvalrequests,verbs=get;create
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=approvalpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.agentidp.io,resources=managedagents,verbs=get

// ApprovalsAPIServer is the M18/D15 durable-approval creation point: a plain-HTTP,
// cluster-internal endpoint guardian (and the gateway ext-proc hook, M18.7) POST a held
// request to, since neither holds a kubeconfig to create the ApprovalRequest itself (D15).
// Restricted at the network layer, not by authentication — see
// charts/agent-idp/templates/approvals/networkpolicy.yaml's doc for why a NetworkPolicy
// ingress rule, not a bearer token, is this milestone's chosen trust boundary (matching
// this operator's existing posture: no other in-cluster HTTP hop in this codebase carries
// its own auth today either).
//
// Deliberately a synchronous request/response server, not a true HTTP long-poll: GET
// /v1/approvals/<ns>/<name> returns the CURRENT phase immediately rather than blocking
// server-side until it changes. "guardian long-polls" (the plan's own words) describes
// guardian's own client-side repeated-polling loop while it holds a request open, not a
// requirement that this server itself block — implementing genuine server-side long-poll
// would mean watching individual objects per in-flight HTTP request, a real complexity
// this synchronous-GET/client-repolls design avoids for no loss of observable behavior.
type ApprovalsAPIServer struct {
	Client client.Client
	// Addr is the listen address, defaulting to fmt.Sprintf(":%d", ApprovalsAPIPort).
	Addr string
}

var _ manager.Runnable = (*ApprovalsAPIServer)(nil)

// Start implements manager.Runnable.
func (s *ApprovalsAPIServer) Start(ctx context.Context) error {
	addr := s.Addr
	if addr == "" {
		addr = fmt.Sprintf(":%d", ApprovalsAPIPort)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/approvals", s.handleCreate)
	mux.HandleFunc("GET /v1/approvals/{namespace}/{name}", s.handleGet)
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// createApprovalRequestBody is POST /v1/approvals' JSON request shape.
type createApprovalRequestBody struct {
	Namespace string                          `json:"namespace"`
	AgentRef  string                          `json:"agentRef"`
	Signature string                          `json:"signature"`
	Subject   platformv1beta1.ApprovalSubject `json:"subject"`
}

// approvalRequestResponse is both handlers' JSON response shape.
type approvalRequestResponse struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Phase     string `json:"phase"`
	// ExpiresAt is when the request expires undecided (its policy's TTL, RFC 3339): how long
	// guardian holds the call it was made for.
	ExpiresAt string `json:"expiresAt,omitempty"`
}

func writeApprovalJSON(w http.ResponseWriter, status int, ar *platformv1beta1.ApprovalRequest) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	resp := approvalRequestResponse{Namespace: ar.Namespace, Name: ar.Name, Phase: ar.Status.Phase}
	if !ar.Spec.ExpiresAt.IsZero() {
		resp.ExpiresAt = ar.Spec.ExpiresAt.UTC().Format(time.RFC3339)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// handleCreate implements the get-or-create half of the 409-hold dedup: a request whose
// (agentRef, signature) pair maps to an ApprovalRequest that already exists and hasn't
// resolved yet returns that SAME object (409 Conflict — "this exact call is already
// pending"), so a retried tool call while a human is still deciding doesn't spawn a second,
// parallel approval. A signature whose prior request already resolved (terminal) gets a
// FRESH ApprovalRequest instead — an old, already-decided approval must never silently
// authorize a brand-new call.
func (s *ApprovalsAPIServer) handleCreate(w http.ResponseWriter, r *http.Request) {
	log := logf.FromContext(r.Context()).WithName("approvals-api")

	var body createApprovalRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if body.Namespace == "" || body.AgentRef == "" || body.Subject.Kind == "" {
		http.Error(w, "namespace, agentRef, and subject.kind are required", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	ma := &platformv1beta1.ManagedAgent{}
	if err := s.Client.Get(ctx, client.ObjectKey{Namespace: body.Namespace, Name: body.AgentRef}, ma); err != nil {
		if !apierrors.IsNotFound(err) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		ma = nil // agentSelector-based policies simply never match; every other criterion still can.
	}

	policy, ttlSeconds, err := s.resolvePolicy(ctx, body.Namespace, body.Subject, ma)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	baseName := approvalRequestName(body.AgentRef, body.Signature)
	existing := &platformv1beta1.ApprovalRequest{}
	getErr := s.Client.Get(ctx, client.ObjectKey{Namespace: body.Namespace, Name: baseName}, existing)
	switch {
	case getErr == nil && time.Now().Before(existing.Spec.ExpiresAt.Time):
		// Reuse the SAME ApprovalRequest for its entire TTL window regardless of phase —
		// Pending (a retry while still awaiting a decision), Approved (found live building
		// M18.7's e2e verification: an earlier version of this check rotated to a BRAND NEW
		// Pending request the instant the old one turned Approved, meaning a retry made
		// even one second after a human approved could never actually benefit from that
		// approval — exactly backwards from "409-hold on same tool signature... proceeds
		// once Approved"), or Denied (repeated identical attempts after a human said no
		// must keep seeing that no, not spam a fresh approval request per retry). Only once
		// this window genuinely elapses (spec.expiresAt passed — the same condition the
		// reconciler uses to flip phase to Expired) does a later identical attempt open a
		// new decision window.
		writeApprovalJSON(w, http.StatusConflict, existing)
		return
	case getErr != nil && !apierrors.IsNotFound(getErr):
		http.Error(w, getErr.Error(), http.StatusInternalServerError)
		return
	}

	name := baseName
	if getErr == nil {
		// The prior request with this exact signature has fully expired — a fresh call
		// opens a fresh decision window, so this can't reuse baseName (still taken).
		name = baseName + "-" + randomHex(4)
	}

	ar := &platformv1beta1.ApprovalRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: body.Namespace},
		Spec: platformv1beta1.ApprovalRequestSpec{
			PolicyRef: policy.Name,
			AgentRef:  body.AgentRef,
			Subject:   body.Subject,
			ExpiresAt: metav1.NewTime(time.Now().Add(time.Duration(ttlSeconds) * time.Second)),
		},
	}
	// Owned by the ManagedAgent when it resolved — an agent deleted mid-hold shouldn't
	// leave its approval requests behind forever. No owner at all (rather than failing the
	// request) when the agent didn't resolve: matching agentSelector-less policies still
	// legitimately create requests for an agentRef this endpoint couldn't Get.
	if ma != nil {
		if err := controllerutil.SetOwnerReference(ma, ar, s.Client.Scheme()); err != nil {
			log.Error(err, "setting owner reference on ApprovalRequest", "name", name)
		}
	}
	if err := s.Client.Create(ctx, ar); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	log.Info("created ApprovalRequest", "namespace", ar.Namespace, "name", ar.Name, "policy", policy.Name)
	writeApprovalJSON(w, http.StatusCreated, ar)
}

// resolvePolicy Lists every ApprovalPolicy in namespace and returns the first (by NAME, a
// deterministic tie-break — this milestone does not implement priority/specificity-based
// conflict resolution between overlapping policies, matching GuardrailPolicy's own
// single-policy-per-agent simplicity) whose match block matches subject/ma. An error here
// means "no policy governs this hold at all" — the caller (guardian/gateway) is expected to
// fall back to its own pre-M18 interim behavior in that case (see
// pkg/guardrails/intuticshim.Proxy.holdThenDeny's doc), not to treat it as a hard failure.
func (s *ApprovalsAPIServer) resolvePolicy(ctx context.Context, namespace string, subject platformv1beta1.ApprovalSubject, ma *platformv1beta1.ManagedAgent) (*platformv1beta1.ApprovalPolicy, int32, error) {
	var policies platformv1beta1.ApprovalPolicyList
	if err := s.Client.List(ctx, &policies, client.InNamespace(namespace)); err != nil {
		return nil, 0, fmt.Errorf("listing ApprovalPolicies in namespace %q: %w", namespace, err)
	}
	slices.SortFunc(policies.Items, func(a, b platformv1beta1.ApprovalPolicy) int { return strings.Compare(a.Name, b.Name) })

	for i := range policies.Items {
		p := &policies.Items[i]
		if matchesApprovalPolicy(p, subject, ma) {
			ttl := int32(approvalRequestDefaultTTLSeconds)
			if p.Spec.TTLSeconds != nil {
				ttl = *p.Spec.TTLSeconds
			}
			return p, ttl, nil
		}
	}
	return nil, 0, fmt.Errorf("no ApprovalPolicy in namespace %q matches this request", namespace)
}

func (s *ApprovalsAPIServer) handleGet(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	name := r.PathValue("name")

	ar := &platformv1beta1.ApprovalRequest{}
	if err := s.Client.Get(r.Context(), client.ObjectKey{Namespace: ns, Name: name}, ar); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeApprovalJSON(w, http.StatusOK, ar)
}

// approvalRequestName is the deterministic ApprovalRequest name for one (agentRef,
// signature) pair — the SAME "hash the identity, name the object from it" idiom
// internal/controller/gateway_extproc_session.go's sessionName uses for AgentSessions
// (bounded well under the 253-char K8s name limit regardless of signature's own length),
// reused here for the identical reason: a plain Get-or-Create with no List/label-selector
// needed to find a prior hold for the same signature.
func approvalRequestName(agentRef, signature string) string {
	sum := sha256.Sum256([]byte(signature))
	return fmt.Sprintf("%s-approval-%s", agentRef, hex.EncodeToString(sum[:])[:12])
}

// randomHex returns n random bytes hex-encoded, for disambiguating a re-request against a
// signature whose prior ApprovalRequest already resolved (see handleCreate).
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
