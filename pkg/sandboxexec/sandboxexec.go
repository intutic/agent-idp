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

// Package sandboxexec is the daemon a SandboxService's sandboxes run (cmd/sandbox-exec): it runs
// the server's commands in the sandbox and writes its uploads, and answers only a bearer of the
// service's token. An init container copies it into the sandbox, so the sandbox's own image needs
// nothing of it.
//
//	POST /exec    {"argv", "cwd", "env", "timeoutSeconds"} -> {"exitCode", "stdout", "stderr"}
//	POST /files?path=<path>   the file as the body -> 204
//	GET  /healthz
package sandboxexec

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Port is the daemon's port in the sandbox.
const Port = 9000

// MaxOutput bounds each of a command's streams.
const MaxOutput = 64 << 20

// KilledExitCode is a command's exit code when it ran past its timeout: 128 + SIGKILL, as a shell
// reports a killed child.
const KilledExitCode = 137

// ExecRequest is a command to run.
type ExecRequest struct {
	Argv []string          `json:"argv"`
	Cwd  string            `json:"cwd,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
	// TimeoutSeconds kills the command (and everything it started) when it runs longer.
	TimeoutSeconds int `json:"timeoutSeconds"`
}

// ExecResult is how a command ended.
type ExecResult struct {
	ExitCode int    `json:"exitCode"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	// Truncated says a stream was longer than MaxOutput and was cut.
	Truncated bool `json:"truncated,omitempty"`
}

// pathTraversal is TrueForge's own rule for a file path.
var pathTraversal = regexp.MustCompile(`(?:^|[\\/])\.\.(?:[\\/]|$)`)

// Daemon serves one sandbox.
type Daemon struct {
	// Token is the bearer every call must carry.
	Token string
	// Workdir is the sandbox's root: relative paths and working directories are under it.
	Workdir string
	// Home is RunAs's home directory (default Workdir).
	Home string
	// MaxUpload bounds a file the server writes.
	MaxUpload int64
	// RunAs, when set, is the user commands run as and files are written for: a daemon started as
	// root in a sandbox whose user cannot be set from outside (an Agent Substrate actor runs its
	// image's user) drops to it.
	RunAs *syscall.Credential
}

// Handler serves the daemon's API.
func (d *Daemon) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /exec", d.auth(d.handleExec))
	mux.HandleFunc("POST /files", d.auth(d.handleFile))
	mux.HandleFunc("GET /files", d.auth(d.handleRead))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	return mux
}

func (d *Daemon) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if d.Token == "" || subtle.ConstantTimeCompare([]byte(got), []byte(d.Token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// resolve is p under the workdir when relative; an absolute path is the sandbox's own business.
func (d *Daemon) resolve(p string) string {
	if p == "" {
		return d.Workdir
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(d.Workdir, p)
}

// capped keeps up to MaxOutput bytes.
type capped struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	truncated bool
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if room := MaxOutput - c.buf.Len(); room < len(p) {
		c.buf.Write(p[:max(room, 0)])
		c.truncated = true
		return len(p), nil
	}
	return c.buf.Write(p)
}

// Run runs req and answers how it ended: an error only when it could not start.
func (d *Daemon) Run(ctx context.Context, req ExecRequest) (ExecResult, error) {
	if len(req.Argv) == 0 {
		return ExecResult{}, errors.New("argv is empty")
	}
	timeout := time.Duration(max(req.TimeoutSeconds, 1)) * time.Second
	cmd := exec.Command(req.Argv[0], req.Argv[1:]...) //nolint:gosec // running the server's commands is the daemon's job
	cmd.Dir = d.resolve(req.Cwd)
	cmd.Env = os.Environ()
	for k, v := range req.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	// Its own process group, so a timeout kills everything the command started.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: d.RunAs}
	if d.RunAs != nil {
		home := d.Home
		if home == "" {
			home = d.Workdir
		}
		cmd.Env = append(cmd.Env, "HOME="+home)
	}
	var stdout, stderr capped
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		// A command that is not there runs nowhere: answer it as a shell would.
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return ExecResult{ExitCode: 127, Stderr: err.Error() + "\n"}, nil
		}
		return ExecResult{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	killed := false
	var err error
	select {
	case err = <-done:
	case <-time.After(timeout):
		killed = true
	case <-ctx.Done():
		killed = true
	}
	if killed {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
	}
	res := ExecResult{Stdout: stdout.buf.String(), Stderr: stderr.buf.String(), Truncated: stdout.truncated || stderr.truncated}
	var exit *exec.ExitError
	switch {
	case killed:
		res.ExitCode = KilledExitCode
	case errors.As(err, &exit):
		res.ExitCode = exit.ExitCode()
		if res.ExitCode < 0 { // ended by a signal
			res.ExitCode = KilledExitCode
		}
	case err != nil:
		return ExecResult{}, err
	}
	return res, nil
}

func (d *Daemon) handleExec(w http.ResponseWriter, r *http.Request) {
	var req ExecRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
		http.Error(w, "decoding the request: "+err.Error(), http.StatusBadRequest)
		return
	}
	res, err := d.Run(r.Context(), req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (d *Daemon) handleFile(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if p == "" || strings.ContainsRune(p, 0) || pathTraversal.MatchString(p) {
		http.Error(w, fmt.Sprintf("path %q is empty or has '..' segments", p), http.StatusBadRequest)
		return
	}
	target := d.resolve(p)
	if err := d.mkdirAll(filepath.Dir(target)); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".upload-*")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	n, err := io.Copy(tmp, io.LimitReader(r.Body, d.MaxUpload+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	case n > d.MaxUpload:
		http.Error(w, fmt.Sprintf("the file is larger than %d bytes", d.MaxUpload), http.StatusRequestEntityTooLarge)
	default:
		err := os.Chmod(tmp.Name(), 0o644)
		if err == nil && d.RunAs != nil {
			err = os.Chown(tmp.Name(), int(d.RunAs.Uid), int(d.RunAs.Gid))
		}
		if err == nil {
			err = os.Rename(tmp.Name(), target)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// mkdirAll makes dir and its missing parents, owned by RunAs when set.
func (d *Daemon) mkdirAll(dir string) error {
	if d.RunAs == nil {
		return os.MkdirAll(dir, 0o755)
	}
	var missing []string
	for p := dir; ; p = filepath.Dir(p) {
		if _, err := os.Stat(p); err == nil || p == filepath.Dir(p) {
			break
		}
		missing = append(missing, p)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, p := range missing {
		if err := os.Chown(p, int(d.RunAs.Uid), int(d.RunAs.Gid)); err != nil {
			return err
		}
	}
	return nil
}

// handleRead streams the file at ?path= back, up to MaxUpload bytes (a larger file is refused,
// not cut short).
func (d *Daemon) handleRead(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if p == "" || strings.ContainsRune(p, 0) || pathTraversal.MatchString(p) {
		http.Error(w, fmt.Sprintf("path %q is empty or has '..' segments", p), http.StatusBadRequest)
		return
	}
	f, err := os.Open(d.resolve(p))
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, fs.ErrNotExist) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	switch {
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	case info.IsDir():
		http.Error(w, p+" is a directory", http.StatusBadRequest)
		return
	case info.Size() > d.MaxUpload:
		http.Error(w, fmt.Sprintf("the file is larger than %d bytes", d.MaxUpload), http.StatusRequestEntityTooLarge)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	_, _ = io.Copy(w, f)
}
