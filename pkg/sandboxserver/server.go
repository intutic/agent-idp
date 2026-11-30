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

// Package sandboxserver serves TrueForge's "truefoundry" sandbox provider contract from the
// platform's sandboxes (a SandboxService, api/v1beta1/sandboxservice_types.go). The contract, as
// TrueForge 0.180.0's TFYSandboxProvider uses it:
//
//   - a sandbox id is "<tenant>.<uuid>", made by the client; there is no create or delete call.
//     A sandbox is created on its first command and deleted after its idle TTL;
//   - POST /exec {sandbox_id, command, cwd?, env?, timeout} answers
//     {"success": true, "response": {"exitCode", "result"}} once the command ran (result is its
//     output), or {"success": false, "error"} when it could not run;
//   - POST /files/upload?sandbox_id=&path= with the file as the body answers {"success": true};
//   - files are read back with exec (stat, base64), so there is no download call.
//
// Each sandbox is a SandboxClaim on the service's warm pool. Commands run through the sandbox's
// own daemon (pkg/sandboxexec, on the pod's IP, the service's token as its bearer): the server holds
// no pods/exec, and a command's result is its stdout then its stderr, exactly what TrueForge reads
// a downloaded file's base64 from.
package sandboxserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/sandboxexec"
)

// LabelSandboxService names the SandboxService a claim (and its pod) belongs to.
const LabelSandboxService = "platform.agentidp.io/sandbox-service"

// LabelNativeSandbox names the SandboxService a Native flavor's Sandbox belongs to. Kept apart from
// LabelSandboxService, which the Sandboxes a claim makes may carry too, so neither is counted
// twice.
const LabelNativeSandbox = "platform.agentidp.io/native-sandbox"

// LabelDockerSandbox marks a Native Docker sandbox's pod (native.docker), privileged in its VM.
const LabelDockerSandbox = "platform.agentidp.io/docker-sandbox"

// AnnotationSandboxID is the product's own id for a sandbox, on its claim.
const AnnotationSandboxID = "platform.agentidp.io/sandbox-id"

// ContainerName is the sandbox pod's container, and Workdir its working directory: the
// sandbox's root, which TrueForge discovers with pwd and keeps its files under. The daemon runs
// as the container's process.
const (
	ContainerName = "sandbox"
	Workdir       = "/workspace"
)

// FieldManager owns the claims' lifecycle the server bumps.
const FieldManager = "agentidp-sandbox-server"

const (
	defaultTimeout = 60 * time.Second
	maxTimeout     = time.Hour
	// readyWait bounds how long a command waits for a new sandbox to start.
	readyWait = 3 * time.Minute
	// bumpEvery bounds how often a sandbox's idle deadline is moved.
	bumpEvery = time.Minute
)

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// pathTraversalRE is TrueForge's own rule for an upload path.
var pathTraversalRE = regexp.MustCompile(`(?:^|[\\/])\.\.(?:[\\/]|$)`)

// Executor reaches a sandbox's daemon at addr (host:port).
type Executor interface {
	Exec(ctx context.Context, addr string, req sandboxexec.ExecRequest) (sandboxexec.ExecResult, error)
	// Upload writes body to path in the sandbox; a refusal is a *DaemonError with its status.
	Upload(ctx context.Context, addr, path string, body io.Reader) error
	// Download opens the file at path in the sandbox; a refusal is a *DaemonError.
	Download(ctx context.Context, addr, path string) (io.ReadCloser, error)
}

// Server serves one SandboxService.
type Server struct {
	Kube      client.Client
	Exec      Executor
	Auth      *Authenticator
	Log       *slog.Logger
	Namespace string
	// Service is the SandboxService's name; WarmPool the pool its claims are made from.
	Service, WarmPool string
	// Tenant is the TrueForge tenant served.
	Tenant       string
	MaxSandboxes int
	IdleTTL      time.Duration
	// MaxUpload bounds an uploaded file (bytes).
	MaxUpload int64
	// Actors, when set, keeps the sandboxes as Agent Substrate actors instead of SandboxClaims.
	Actors *ActorSandboxes
	// External, when set, keeps a Native service's sandboxes as an external provider's objects
	// (external.go) instead of Sandboxes.
	External *ExternalConfig
	// Dial checks that an external sandbox's daemon accepts a connection; nil dials TCP.
	Dial func(ctx context.Context, addr string) error
	// Native serves the Native flavor (native.go) in place of TrueForge's contract: DefaultImage is
	// the service's own image, Images the prefixes a caller may start a sandbox from.
	Native       bool
	DefaultImage string
	Images       []string
	// Docker lets a Native caller start a Docker sandbox, privileged in its VM (native.docker).
	Docker bool
	Clock  func() time.Time

	mu     sync.Mutex
	pods   map[string]string    // claim → its daemon's address
	bumped map[string]time.Time // claim → last idle-deadline move
	create sync.Mutex           // serializes the limit check with a create
}

func (s *Server) now() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}
	return time.Now()
}

// Handler serves the contract.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	if s.Native {
		s.nativeRoutes(mux)
	} else {
		mux.HandleFunc("POST /exec", s.Auth.Wrap(s.handleExec))
		mux.HandleFunc("POST /files/upload", s.Auth.Wrap(s.handleUpload))
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	return mux
}

// httpError is a failure before a command ran, with its status.
type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

func fail(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": msg})
}

func failErr(w http.ResponseWriter, err error) {
	if he, ok := errors.AsType[*httpError](err); ok {
		fail(w, he.status, he.msg)
		return
	}
	fail(w, http.StatusInternalServerError, err.Error())
}

// claimName is the claim of sandbox id, after checking the id is the served tenant's.
func (s *Server) claimName(id string) (string, error) {
	tenant, rest, ok := strings.Cut(id, ".")
	if !ok || tenant != s.Tenant {
		return "", &httpError{http.StatusForbidden, "Sandbox does not belong to tenant " + s.Tenant}
	}
	rest = strings.ToLower(rest)
	if !uuidRE.MatchString(rest) {
		return "", &httpError{http.StatusBadRequest, "sandbox_id must be <tenant>.<uuid>"}
	}
	return "sbx-" + rest, nil
}

type execRequest struct {
	SandboxID string            `json:"sandbox_id"`
	Command   string            `json:"command"`
	Cwd       string            `json:"cwd"`
	Env       map[string]string `json:"env"`
	Timeout   float64           `json:"timeout"`
}

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// daemonRequest is the command as the daemon runs it: a shell, in cwd, with env, killed (with
// everything it started) at timeout.
func daemonRequest(req execRequest, timeout time.Duration) sandboxexec.ExecRequest {
	return sandboxexec.ExecRequest{Argv: []string{"sh", "-c", req.Command}, Cwd: req.Cwd, Env: req.Env,
		TimeoutSeconds: int(timeout.Seconds())}
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	var req execRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "decoding the request: "+err.Error())
		return
	}
	if req.Command == "" {
		fail(w, http.StatusBadRequest, "command is empty")
		return
	}
	for k := range req.Env {
		if !envNameRE.MatchString(k) {
			fail(w, http.StatusBadRequest, fmt.Sprintf("env name %q is not a variable name", k))
			return
		}
	}
	timeout := defaultTimeout
	if req.Timeout > 0 {
		timeout = min(time.Duration(req.Timeout*float64(time.Second)), maxTimeout)
	}
	timeout = max(timeout.Round(time.Second), time.Second)
	claim, err := s.claimName(req.SandboxID)
	if err != nil {
		failErr(w, err)
		return
	}
	addr, err := s.acquire(r.Context(), claim, req.SandboxID)
	if err != nil {
		failErr(w, err)
		return
	}
	defer s.release(claim)
	// The daemon kills the command at timeout; the call itself gets a little longer.
	ctx, cancel := context.WithTimeout(r.Context(), timeout+15*time.Second)
	defer cancel()
	res, err := s.Exec.Exec(ctx, addr, daemonRequest(req, timeout))
	if err != nil {
		s.forget(claim)
		fail(w, http.StatusBadGateway, "running the command: "+err.Error())
		return
	}
	result := res.Stdout + res.Stderr
	if res.Truncated {
		result += "\n[output truncated]"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "response": map[string]any{"exitCode": res.ExitCode, "result": result}})
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	id, path := r.URL.Query().Get("sandbox_id"), r.URL.Query().Get("path")
	if path == "" || strings.ContainsRune(path, 0) {
		fail(w, http.StatusBadRequest, "path is empty")
		return
	}
	if pathTraversalRE.MatchString(path) {
		fail(w, http.StatusBadRequest, `Path must not contain ".." segments: `+path)
		return
	}
	if r.ContentLength > s.MaxUpload {
		fail(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the file is larger than %d bytes", s.MaxUpload))
		return
	}
	claim, err := s.claimName(id)
	if err != nil {
		failErr(w, err)
		return
	}
	addr, err := s.acquire(r.Context(), claim, id)
	if err != nil {
		failErr(w, err)
		return
	}
	defer s.release(claim)
	body := &limited{r: r.Body, left: s.MaxUpload}
	err = s.Exec.Upload(r.Context(), addr, path, body)
	var refused *DaemonError
	switch {
	case body.over:
		fail(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the file is larger than %d bytes", s.MaxUpload))
	case errors.As(err, &refused):
		fail(w, refused.Status, "writing "+path+": "+refused.Msg)
	case err != nil:
		s.forget(claim)
		fail(w, http.StatusBadGateway, "writing the file: "+err.Error())
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
	}
}

// limited reads at most left bytes, noting a body that had more.
type limited struct {
	r    io.Reader
	left int64
	over bool
}

func (l *limited) Read(p []byte) (int, error) {
	if l.left <= 0 {
		var one [1]byte
		if n, _ := l.r.Read(one[:]); n > 0 {
			l.over = true
		}
		return 0, io.EOF
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	return n, err
}

// acquire answers where sandbox id's daemon is reached, making the sandbox if it does not exist;
// release must follow.
func (s *Server) acquire(ctx context.Context, claim, id string) (string, error) {
	if s.Actors != nil {
		return s.Actors.Acquire(ctx, claim, id)
	}
	return s.ensure(ctx, claim, id)
}

func (s *Server) release(claim string) {
	if s.Actors != nil {
		s.Actors.Release(claim)
	}
}

func (s *Server) forget(claim string) {
	s.mu.Lock()
	delete(s.pods, claim)
	s.mu.Unlock()
}

func (s *Server) newClaim() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(sandbox.SandboxClaimGVK)
	return u
}

// ensure answers the address of claim's daemon, making the sandbox if it does not exist, and
// moves its idle deadline.
func (s *Server) ensure(ctx context.Context, claim, id string) (string, error) {
	s.mu.Lock()
	pod, known := s.pods[claim]
	s.mu.Unlock()
	if known {
		s.bump(ctx, claim)
		return pod, nil
	}
	live := s.newClaim()
	err := s.Kube.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: claim}, live)
	switch {
	case apierrors.IsNotFound(err):
		if _, err = s.createClaim(ctx, claim, id); err != nil {
			return "", err
		}
	case err != nil:
		return "", err
	case live.GetLabels()[LabelSandboxService] != s.Service:
		return "", &httpError{http.StatusForbidden, "Sandbox does not belong to tenant " + s.Tenant}
	}
	pod, err = s.awaitDaemon(ctx, claim)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	if s.pods == nil {
		s.pods = map[string]string{}
	}
	s.pods[claim] = pod
	s.mu.Unlock()
	s.bump(ctx, claim)
	return pod, nil
}

func (s *Server) createClaim(ctx context.Context, claim, id string) (*unstructured.Unstructured, error) {
	s.create.Lock()
	defer s.create.Unlock()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(sandbox.SandboxClaimGVK.GroupVersion().WithKind("SandboxClaimList"))
	if err := s.Kube.List(ctx, list, client.InNamespace(s.Namespace), client.MatchingLabels{LabelSandboxService: s.Service}); err != nil {
		return nil, err
	}
	if len(list.Items) >= s.MaxSandboxes {
		return nil, &httpError{http.StatusTooManyRequests, fmt.Sprintf("this sandbox service runs at most %d sandboxes", s.MaxSandboxes)}
	}
	u, err := sandbox.BuildNamedClaim(s.Namespace, claim, s.WarmPool, map[string]string{LabelSandboxService: s.Service})
	if err != nil {
		return nil, err
	}
	u.SetAnnotations(map[string]string{AnnotationSandboxID: id})
	lifecycle := map[string]any{"shutdownTime": s.now().Add(s.IdleTTL).UTC().Format(time.RFC3339), "shutdownPolicy": "Delete"}
	if err := unstructured.SetNestedMap(u.Object, lifecycle, "spec", "lifecycle"); err != nil {
		return nil, err
	}
	if err := s.Kube.Create(ctx, u); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, err
	}
	s.mu.Lock()
	if s.bumped == nil {
		s.bumped = map[string]time.Time{}
	}
	s.bumped[claim] = s.now()
	s.mu.Unlock()
	s.Log.Info("sandbox created", "sandbox", id, "claim", claim)
	return u, nil
}

// awaitDaemon waits for claim to be Ready and answers its daemon's address.
func (s *Server) awaitDaemon(ctx context.Context, claim string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, readyWait)
	defer cancel()
	for {
		live := s.newClaim()
		if err := s.Kube.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: claim}, live); err != nil && !apierrors.IsNotFound(err) {
			return "", err
		} else if err == nil {
			if ready, _ := sandbox.ClaimReady(live); ready {
				pods := &corev1.PodList{}
				if err := s.Kube.List(ctx, pods, client.InNamespace(s.Namespace),
					client.MatchingLabels{sandbox.ClaimUIDLabel: string(live.GetUID())}); err != nil {
					return "", err
				}
				for _, p := range pods.Items {
					if p.Status.Phase == corev1.PodRunning && p.DeletionTimestamp == nil && p.Status.PodIP != "" {
						return net.JoinHostPort(p.Status.PodIP, strconv.Itoa(sandboxexec.Port)), nil
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", &httpError{http.StatusServiceUnavailable, "the sandbox did not start within " + readyWait.String()}
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// bump moves claim's idle deadline to IdleTTL from now, at most once a minute, and at least every
// quarter of IdleTTL: with a TTL near a minute, a once-a-minute bump let a sandbox in steady use
// expire between bumps (found live on GKE, 2026-11-12).
func (s *Server) bump(ctx context.Context, claim string) {
	s.mu.Lock()
	if s.bumped == nil {
		s.bumped = map[string]time.Time{}
	}
	last, now := s.bumped[claim], s.now()
	due := now.Sub(last) >= min(bumpEvery, s.IdleTTL/4)
	if due {
		s.bumped[claim] = now
	}
	s.mu.Unlock()
	if !due {
		return
	}
	patch, err := sandbox.BuildNamedTTLPatch(s.Namespace, claim, now.Add(s.IdleTTL))
	if err == nil {
		//nolint:staticcheck // client.Apply on unstructured: see internal/controller/ssa.go.
		err = s.Kube.Patch(ctx, patch, client.Apply, client.FieldOwner(FieldManager), client.ForceOwnership)
	}
	if err != nil {
		s.Log.Warn("moving the sandbox's idle deadline", "claim", claim, "err", err)
	}
}
