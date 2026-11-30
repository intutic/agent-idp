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

package sandboxserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/intutic/agent-idp/pkg/sandbox"
	"github.com/intutic/agent-idp/pkg/substrate/ateapipb"
)

// The Native flavor: the platform's own sandbox API. A caller creates a sandbox from an image it
// names (within the service's allowed prefixes), runs commands in it, moves files both ways, and
// deletes it. Each sandbox is a Sandbox object of its own, made from the service's SandboxTemplate
// with the caller's image; it is deleted after its TTL of no use.
//
//	POST   /v1/sandboxes                     {image?, env?, ttlSeconds?, docker?}  → 201 {id}
//	GET    /v1/sandboxes/{id}                                             → {id, image, ready}
//	DELETE /v1/sandboxes/{id}                                             → 204
//	POST   /v1/sandboxes/{id}/exec           {command, cwd?, env?, timeoutSeconds?}
//	                                                                      → {exitCode, stdout, stderr, truncated}
//	PUT    /v1/sandboxes/{id}/files?path=    the file as the body         → 204
//	GET    /v1/sandboxes/{id}/files?path=                                 → the file

// maxNativeTTL bounds a Native sandbox's TTL.
const maxNativeTTL = 24 * time.Hour

// digestRE matches an image pinned by digest, as Agent Substrate runs only those.
var digestRE = regexp.MustCompile(`@sha256:[a-f0-9]{64}$`)

// annotationTTL is a Native sandbox's TTL in seconds, on its Sandbox.
const annotationTTL = "platform.agentidp.io/ttl-seconds"

func (s *Server) nativeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/sandboxes", s.Auth.Wrap(s.nativeCreate))
	mux.HandleFunc("GET /v1/sandboxes/{id}", s.Auth.Wrap(s.nativeGet))
	mux.HandleFunc("DELETE /v1/sandboxes/{id}", s.Auth.Wrap(s.nativeDelete))
	mux.HandleFunc("POST /v1/sandboxes/{id}/exec", s.Auth.Wrap(s.nativeExec))
	mux.HandleFunc("PUT /v1/sandboxes/{id}/files", s.Auth.Wrap(s.nativePut))
	mux.HandleFunc("GET /v1/sandboxes/{id}/files", s.Auth.Wrap(s.nativeGetFile))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// nativeFail answers {error} with status.
func nativeFail(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func nativeFailErr(w http.ResponseWriter, err error) {
	if he, ok := errors.AsType[*httpError](err); ok {
		nativeFail(w, he.status, he.msg)
		return
	}
	nativeFail(w, http.StatusInternalServerError, err.Error())
}

// nativeName is the Sandbox of id, after checking the id's shape.
func nativeName(id string) (string, error) {
	if !uuidRE.MatchString(id) {
		return "", &httpError{http.StatusBadRequest, "a sandbox id is a lower-case UUID"}
	}
	return "nsbx-" + id, nil
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// FullImageName is image with Docker Hub's defaults made explicit: "python:3.12" is
// "docker.io/library/python:3.12", "alexgshaw/x" is "docker.io/alexgshaw/x".
func FullImageName(image string) string {
	first, rest, ok := strings.Cut(image, "/")
	switch {
	case !ok:
		return "docker.io/library/" + image
	case strings.ContainsAny(first, ".:") || first == "localhost":
		return image
	default:
		return "docker.io/" + first + "/" + rest
	}
}

// imageAllowed reports whether a caller may start a sandbox from image: the service's own image,
// or one under an allowed prefix.
func (s *Server) imageAllowed(image string) bool {
	if image == s.DefaultImage {
		return true
	}
	full := FullImageName(image)
	for _, p := range s.Images {
		if p != "" && (strings.HasPrefix(full, p) || strings.HasPrefix(full, FullImageName(p))) {
			return true
		}
	}
	return false
}

type nativeCreateRequest struct {
	Image      string            `json:"image"`
	Env        map[string]string `json:"env"`
	TTLSeconds int               `json:"ttlSeconds"`
	// Docker asks for a Docker sandbox: privileged inside its VM (native.docker).
	Docker bool `json:"docker"`
}

func (s *Server) nativeCreate(w http.ResponseWriter, r *http.Request) {
	var req nativeCreateRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		nativeFail(w, http.StatusBadRequest, "decoding the request: "+err.Error())
		return
	}
	if req.Image == "" {
		req.Image = s.DefaultImage
	}
	if !s.imageAllowed(req.Image) {
		nativeFail(w, http.StatusForbidden, fmt.Sprintf("image %s is not under an allowed prefix of this sandbox service (native.images)", req.Image))
		return
	}
	if msg := sandboxEnvProblem(req.Env); msg != "" {
		nativeFail(w, http.StatusBadRequest, msg)
		return
	}
	ttl := s.IdleTTL
	if req.TTLSeconds > 0 {
		ttl = min(time.Duration(req.TTLSeconds)*time.Second, maxNativeTTL)
	}
	if req.Docker && !s.Docker {
		nativeFail(w, http.StatusForbidden, "this sandbox service does not start Docker sandboxes (native.docker)")
		return
	}
	id := newUUID()
	create := func(ctx context.Context, id, image string, env map[string]string, ttl time.Duration) error {
		return s.nativeMake(ctx, id, image, env, ttl, req.Docker)
	}
	if s.External != nil {
		create = s.externalMake
	}
	if s.Actors != nil {
		if !digestRE.MatchString(req.Image) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"reason": "DigestRequired", "error": "this sandbox service runs " +
				"Agent Substrate actors, which run only images pinned by digest: name " + req.Image + " as image@sha256:<digest>"})
			return
		}
		create = s.Actors.CreateNative
	}
	if err := create(r.Context(), id, req.Image, req.Env, ttl); err != nil {
		nativeFailErr(w, err)
		return
	}
	s.Log.Info("sandbox created", "sandbox", id, "image", req.Image)
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

// sandboxEnvProblem says why a sandbox's environment is refused ("" when it is not): a name that
// is not a variable name; one of the exec daemon's own settings (SANDBOX_EXEC_*), which would
// otherwise reach the daemon and could turn off its drop to the sandbox user or its token; a value
// with a control character or a Unicode line break, which no command needs and which a provider
// writing the environment into a file would have to escape.
func sandboxEnvProblem(env map[string]string) string {
	for k, v := range env {
		if !envNameRE.MatchString(k) {
			return fmt.Sprintf("env name %q is not a variable name", k)
		}
		if strings.HasPrefix(k, "SANDBOX_EXEC_") {
			return fmt.Sprintf("env name %s is the exec daemon's own setting", k)
		}
		for _, r := range v {
			if (r < 0x20 && r != '\t') || r == 0x7f || r == 0x85 || r == 0x2028 || r == 0x2029 {
				return fmt.Sprintf("env %s holds a control character or line break", k)
			}
		}
	}
	return ""
}

// nativeMake creates sandbox id's Sandbox from the service's template, with image and env; a
// Docker sandbox's container runs privileged (the operator allows native.docker only under Kata,
// where that is the guest's, not the node's).
func (s *Server) nativeMake(ctx context.Context, id, image string, env map[string]string, ttl time.Duration, docker bool) error {
	s.create.Lock()
	defer s.create.Unlock()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(sandbox.SandboxGVK.GroupVersion().WithKind("SandboxList"))
	if err := s.Kube.List(ctx, list, client.InNamespace(s.Namespace), client.MatchingLabels{LabelNativeSandbox: s.Service}); err != nil {
		return err
	}
	if len(list.Items) >= s.MaxSandboxes {
		return &httpError{http.StatusTooManyRequests, fmt.Sprintf("this sandbox service runs at most %d sandboxes", s.MaxSandboxes)}
	}
	tmpl := &unstructured.Unstructured{}
	tmpl.SetGroupVersionKind(sandbox.SandboxTemplateGVK)
	if err := s.Kube.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: s.WarmPool}, tmpl); err != nil {
		return fmt.Errorf("reading the service's SandboxTemplate %s: %w", s.WarmPool, err)
	}
	podTemplate, found, err := unstructured.NestedMap(tmpl.Object, "spec", "podTemplate")
	if err != nil || !found {
		return fmt.Errorf("the service's SandboxTemplate %s has no podTemplate", s.WarmPool)
	}
	containers, _, _ := unstructured.NestedSlice(podTemplate, "spec", "containers")
	for i, c := range containers {
		cm, ok := c.(map[string]any)
		if !ok || cm["name"] != ContainerName {
			continue
		}
		cm["image"] = image
		if docker {
			cm["securityContext"] = map[string]any{"privileged": true, "allowPrivilegeEscalation": true}
		}
		vars, _ := cm["env"].([]any)
		for _, k := range sortedKeys(env) {
			vars = append(vars, map[string]any{"name": k, "value": env[k]})
		}
		cm["env"] = vars
		containers[i] = cm
	}
	if err := unstructured.SetNestedSlice(podTemplate, containers, "spec", "containers"); err != nil {
		return err
	}
	if docker {
		// Admission (the chart's Kyverno policy) admits a privileged container only under a VM
		// RuntimeClass; the label says which sandboxes asked for it.
		labels, _, _ := unstructured.NestedStringMap(podTemplate, "metadata", "labels")
		if labels == nil {
			labels = map[string]string{}
		}
		labels[LabelDockerSandbox] = "true"
		if err := unstructured.SetNestedStringMap(podTemplate, labels, "metadata", "labels"); err != nil {
			return err
		}
	}
	sb := &unstructured.Unstructured{}
	sb.SetGroupVersionKind(sandbox.SandboxGVK)
	name, _ := nativeName(id)
	sb.SetNamespace(s.Namespace)
	sb.SetName(name)
	sb.SetLabels(map[string]string{LabelNativeSandbox: s.Service})
	sb.SetAnnotations(map[string]string{AnnotationSandboxID: id, annotationTTL: strconv.Itoa(int(ttl.Seconds()))})
	if err := unstructured.SetNestedField(sb.Object, map[string]any{
		"podTemplate":    podTemplate,
		"shutdownPolicy": "Delete",
		"shutdownTime":   s.now().Add(ttl).UTC().Format(time.RFC3339),
	}, "spec"); err != nil {
		return err
	}
	if err := s.Kube.Create(ctx, sb); err != nil {
		return err
	}
	s.mu.Lock()
	if s.bumped == nil {
		s.bumped = map[string]time.Time{}
	}
	s.bumped[name] = s.now()
	s.mu.Unlock()
	return nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// nativeSandbox reads sandbox id's Sandbox, refusing one of another service.
func (s *Server) nativeSandbox(ctx context.Context, id string) (*unstructured.Unstructured, error) {
	name, err := nativeName(id)
	if err != nil {
		return nil, err
	}
	sb := &unstructured.Unstructured{}
	sb.SetGroupVersionKind(s.nativeKind())
	if err := s.Kube.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: name}, sb); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, &httpError{http.StatusNotFound, "no sandbox " + id}
		}
		return nil, err
	}
	if sb.GetLabels()[LabelNativeSandbox] != s.Service || sb.GetDeletionTimestamp() != nil {
		return nil, &httpError{http.StatusNotFound, "no sandbox " + id}
	}
	return sb, nil
}

func (s *Server) nativeGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.Actors != nil {
		if _, err := nativeName(id); err != nil {
			nativeFailErr(w, err)
			return
		}
		act, err := s.Actors.NativeActor(r.Context(), id)
		if err != nil {
			nativeFailErr(w, err)
			return
		}
		// A suspended actor resumes on its first call: it is as ready as a running one.
		state := act.GetStatus().GetState()
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "image": s.Actors.TemplateImage(r.Context(), act.GetActorTemplate().GetName()),
			"ready": state == ateapipb.ActorState_ACTOR_STATE_RUNNING || state == ateapipb.ActorState_ACTOR_STATE_SUSPENDED})
		return
	}
	sb, err := s.nativeSandbox(r.Context(), id)
	if err != nil {
		nativeFailErr(w, err)
		return
	}
	ready, image := s.sandboxReady(sb)
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "image": image, "ready": ready})
}

func (s *Server) nativeDelete(w http.ResponseWriter, r *http.Request) {
	if s.Actors != nil {
		if _, err := nativeName(r.PathValue("id")); err != nil {
			nativeFailErr(w, err)
			return
		}
		act, err := s.Actors.NativeActor(r.Context(), r.PathValue("id"))
		if err != nil {
			nativeFailErr(w, err)
			return
		}
		s.Actors.Delete(r.Context(), act.GetMetadata().GetName())
		s.Log.Info("sandbox deleted", "sandbox", r.PathValue("id"))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	sb, err := s.nativeSandbox(r.Context(), r.PathValue("id"))
	if err != nil {
		nativeFailErr(w, err)
		return
	}
	if err := s.Kube.Delete(r.Context(), sb); err != nil && !apierrors.IsNotFound(err) {
		nativeFailErr(w, err)
		return
	}
	s.forget(sb.GetName())
	s.Log.Info("sandbox deleted", "sandbox", r.PathValue("id"))
	w.WriteHeader(http.StatusNoContent)
}

// nativeAddr answers where sandbox id's daemon is reached, waiting for it to start, and moves its
// shutdown time; release must follow the call.
func (s *Server) nativeAddr(ctx context.Context, id string) (addr, name string, release func(), err error) {
	if s.Actors != nil {
		if _, err := nativeName(id); err != nil {
			return "", "", nil, err
		}
		act, err := s.Actors.NativeActor(ctx, id)
		if err != nil {
			return "", "", nil, err
		}
		name := act.GetMetadata().GetName()
		addr, err := s.Actors.Use(ctx, name)
		if err != nil {
			return "", "", nil, err
		}
		return addr, name, func() { s.Actors.Release(name) }, nil
	}
	addr, name, err = s.nativePodAddr(ctx, id)
	return addr, name, func() {}, err
}

// nativePodAddr is nativeAddr for a Sandbox object.
func (s *Server) nativePodAddr(ctx context.Context, id string) (string, string, error) {
	sb, err := s.nativeSandbox(ctx, id)
	if err != nil {
		return "", "", err
	}
	name := sb.GetName()
	s.mu.Lock()
	addr, known := s.pods[name]
	s.mu.Unlock()
	if !known {
		wait, cancel := context.WithTimeout(ctx, readyWait)
		defer cancel()
		for {
			var failure string
			if addr, failure = s.sandboxAddress(sb); addr != "" {
				break
			}
			if failure != "" {
				return "", "", &httpError{http.StatusServiceUnavailable, "the sandbox cannot run: " + failure}
			}
			select {
			case <-wait.Done():
				return "", "", &httpError{http.StatusServiceUnavailable, "the sandbox did not start within " + readyWait.String()}
			case <-time.After(500 * time.Millisecond):
			}
			if sb, err = s.nativeSandbox(wait, id); err != nil {
				return "", "", err
			}
		}
		// An external provider reports its machine ready once it runs at its address; the daemon
		// may still be starting there. The server, which the sandbox's policy admits, waits for it.
		if s.External != nil {
			if err := s.awaitListening(wait, addr); err != nil {
				return "", "", err
			}
			s.markReachable(ctx, sb)
		}
		s.mu.Lock()
		if s.pods == nil {
			s.pods = map[string]string{}
		}
		s.pods[name] = addr
		s.mu.Unlock()
	}
	s.nativeBump(ctx, sb)
	return addr, name, nil
}

// nativeBump moves sb's shutdown time to its TTL from now, at most once a minute, and at least
// every quarter of its TTL.
func (s *Server) nativeBump(ctx context.Context, sb *unstructured.Unstructured) {
	secs, _ := strconv.Atoi(sb.GetAnnotations()[annotationTTL])
	ttl := time.Duration(secs) * time.Second
	if ttl <= 0 {
		ttl = s.IdleTTL
	}
	s.mu.Lock()
	if s.bumped == nil {
		s.bumped = map[string]time.Time{}
	}
	last, now := s.bumped[sb.GetName()], s.now()
	due := now.Sub(last) >= min(bumpEvery, ttl/4)
	if due {
		s.bumped[sb.GetName()] = now
	}
	s.mu.Unlock()
	if !due {
		return
	}
	if err := s.Kube.Patch(ctx, sb, s.deadlinePatch(now.Add(ttl))); err != nil {
		s.Log.Warn("moving the sandbox's shutdown time", "sandbox", sb.GetName(), "err", err)
	}
}

type nativeExecRequest struct {
	Command        string            `json:"command"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env"`
	TimeoutSeconds int               `json:"timeoutSeconds"`
}

func (s *Server) nativeExec(w http.ResponseWriter, r *http.Request) {
	var req nativeExecRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
		nativeFail(w, http.StatusBadRequest, "decoding the request: "+err.Error())
		return
	}
	if req.Command == "" {
		nativeFail(w, http.StatusBadRequest, "command is empty")
		return
	}
	for k := range req.Env {
		if !envNameRE.MatchString(k) {
			nativeFail(w, http.StatusBadRequest, fmt.Sprintf("env name %q is not a variable name", k))
			return
		}
	}
	timeout := defaultTimeout
	if req.TimeoutSeconds > 0 {
		timeout = min(time.Duration(req.TimeoutSeconds)*time.Second, maxTimeout)
	}
	addr, name, release, err := s.nativeAddr(r.Context(), r.PathValue("id"))
	if err != nil {
		nativeFailErr(w, err)
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(r.Context(), timeout+15*time.Second)
	defer cancel()
	res, err := s.Exec.Exec(ctx, addr, daemonRequest(execRequest{Command: req.Command, Cwd: req.Cwd, Env: req.Env}, timeout))
	if err != nil {
		s.forget(name)
		nativeFail(w, http.StatusBadGateway, "running the command: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"exitCode": res.ExitCode, "stdout": res.Stdout, "stderr": res.Stderr, "truncated": res.Truncated})
}

// filePath is the request's ?path=, or why it cannot be used.
func filePath(r *http.Request) (string, error) {
	p := r.URL.Query().Get("path")
	if p == "" || strings.ContainsRune(p, 0) {
		return "", &httpError{http.StatusBadRequest, "path is empty"}
	}
	if pathTraversalRE.MatchString(p) {
		return "", &httpError{http.StatusBadRequest, `path must not contain ".." segments: ` + p}
	}
	return p, nil
}

func (s *Server) nativePut(w http.ResponseWriter, r *http.Request) {
	p, err := filePath(r)
	if err != nil {
		nativeFailErr(w, err)
		return
	}
	if r.ContentLength > s.MaxUpload {
		nativeFail(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the file is larger than %d bytes", s.MaxUpload))
		return
	}
	addr, name, release, err := s.nativeAddr(r.Context(), r.PathValue("id"))
	if err != nil {
		nativeFailErr(w, err)
		return
	}
	defer release()
	body := &limited{r: r.Body, left: s.MaxUpload}
	err = s.Exec.Upload(r.Context(), addr, p, body)
	var refused *DaemonError
	switch {
	case body.over:
		nativeFail(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the file is larger than %d bytes", s.MaxUpload))
	case errors.As(err, &refused):
		nativeFail(w, refused.Status, "writing "+p+": "+refused.Msg)
	case err != nil:
		s.forget(name)
		nativeFail(w, http.StatusBadGateway, "writing the file: "+err.Error())
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) nativeGetFile(w http.ResponseWriter, r *http.Request) {
	p, err := filePath(r)
	if err != nil {
		nativeFailErr(w, err)
		return
	}
	addr, name, release, err := s.nativeAddr(r.Context(), r.PathValue("id"))
	if err != nil {
		nativeFailErr(w, err)
		return
	}
	defer release()
	body, err := s.Exec.Download(r.Context(), addr, p)
	var refused *DaemonError
	switch {
	case errors.As(err, &refused):
		nativeFail(w, refused.Status, "reading "+p+": "+refused.Msg)
		return
	case err != nil:
		s.forget(name)
		nativeFail(w, http.StatusBadGateway, "reading the file: "+err.Error())
		return
	}
	defer func() { _ = body.Close() }()
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = io.Copy(w, body)
}
