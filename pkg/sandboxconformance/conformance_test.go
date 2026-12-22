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

package sandboxconformance

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeService is a Native sandbox service whose sandboxes are local directories, commands run by
// the local sh: enough to check the checks themselves. It caps output at capBytes, not 64 MiB.
type fakeService struct {
	mu          sync.Mutex
	dirs        map[string]string
	max         int
	n           int
	brokenFiles bool
}

func (f *fakeService) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/sandboxes", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.dirs) >= f.max {
			http.Error(w, `{"error":"full"}`, http.StatusTooManyRequests)
			return
		}
		f.n++
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", f.n)
		f.dirs[id] = t.TempDir()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
	})
	dir := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		f.mu.Lock()
		defer f.mu.Unlock()
		d, ok := f.dirs[r.PathValue("id")]
		if !ok {
			http.Error(w, `{"error":"no sandbox"}`, http.StatusNotFound)
		}
		return d, ok
	}
	mux.HandleFunc("GET /v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := dir(w, r); ok {
			_, _ = io.WriteString(w, `{"ready":true}`)
		}
	})
	mux.HandleFunc("DELETE /v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		delete(f.dirs, r.PathValue("id"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /v1/sandboxes/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		d, ok := dir(w, r)
		if !ok {
			return
		}
		var req struct {
			Command        string
			Cwd            string
			Env            map[string]string
			TimeoutSeconds int
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		timeout := 30 * time.Second
		if req.TimeoutSeconds > 0 {
			timeout = time.Duration(req.TimeoutSeconds) * time.Second
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", req.Command)
		cmd.Dir = filepath.Join(d, req.Cwd)
		if filepath.IsAbs(req.Cwd) {
			cmd.Dir = req.Cwd
		}
		cmd.WaitDelay = time.Second // the killed shell's children would hold its pipes open
		// The sandbox's own HOME, never the test runner's: the checks write under $HOME.
		cmd.Env = append(os.Environ(), "HOME="+d)
		for k, v := range req.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		var out, errb strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"exitCode": code, "stdout": out.String(), "stderr": errb.String()})
	})
	mux.HandleFunc("PUT /v1/sandboxes/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		d, ok := dir(w, r)
		if !ok {
			return
		}
		p := sandboxPath(d, r.URL.Query().Get("path"))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		b, _ := io.ReadAll(r.Body)
		if f.brokenFiles {
			b = b[:len(b)/2]
		}
		_ = os.WriteFile(p, b, 0o644)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1/sandboxes/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		if d, ok := dir(w, r); ok {
			http.ServeFile(w, r, sandboxPath(d, r.URL.Query().Get("path")))
		}
	})
	return mux
}

// sandboxPath resolves a file path in a sandbox rooted at d: absolute paths must already be under
// d (the sandbox's HOME), relative ones are under d.
func sandboxPath(d, p string) string {
	if filepath.IsAbs(p) && strings.HasPrefix(filepath.Clean(p), d+string(filepath.Separator)) {
		return filepath.Clean(p)
	}
	return filepath.Join(d, p)
}

func runOnly(t *testing.T, o Options, ids ...string) map[string]Result {
	t.Helper()
	out := map[string]Result{}
	for _, c := range checks {
		for _, id := range ids {
			if c.id == id {
				skip, err := c.run(context.Background(), o)
				out[id] = Result{ID: id, Passed: err == nil && skip == "", Skipped: skip != "", Detail: fmt.Sprint(err, skip)}
			}
		}
	}
	return out
}

func TestChecksAgainstALocalService(t *testing.T) {
	f := &fakeService{dirs: map[string]string{}, max: 6}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	o := Options{Main: &Service{Base: srv.URL}, MaxSandboxes: 6, StartTimeout: 10 * time.Second}
	got := runOnly(t, o, "start", "exec", "workdir-env", "timeout", "files", "max-sandboxes", "delete", "concurrency", "kernel", "profile:images")
	for _, id := range []string{"start", "exec", "workdir-env", "timeout", "files", "max-sandboxes", "delete", "concurrency"} {
		if !got[id].Passed {
			t.Errorf("%s failed on a conformant service: %s", id, got[id].Detail)
		}
	}
	for _, id := range []string{"kernel", "profile:images"} {
		if !got[id].Skipped {
			t.Errorf("%s should skip here (HostKernel, no caller image): %+v", id, got[id])
		}
	}
	if len(f.dirs) != 0 {
		t.Errorf("%d sandboxes left behind", len(f.dirs))
	}

	f.brokenFiles = true
	if r := runOnly(t, o, "files")["files"]; r.Passed {
		t.Error("a service that loses half a file passed")
	}
	o.Sandboxed, o.NodeKernels = true, []string{strings.TrimSpace(uname(t))}
	if r := runOnly(t, o, "kernel")["kernel"]; r.Passed || r.Skipped {
		t.Errorf("a Sandboxed class on the node's own kernel passed: %+v", r)
	}
}

func TestMetadataCheck(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3: ", err)
	}
	f := &fakeService{dirs: map[string]string{}, max: 6}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	answers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("1234")) }))
	defer answers.Close()
	refuses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "denied", http.StatusForbidden) }))
	defer refuses.Close()
	defer func(saved []string) { metadataURLs = saved }(metadataURLs)

	o := Options{Main: &Service{Base: srv.URL}, Internet: &Service{Base: srv.URL}, StartTimeout: 10 * time.Second}
	metadataURLs = []string{refuses.URL + "/computeMetadata/v1/instance/id", "http://127.0.0.1:1/unreachable"}
	if r := runOnly(t, o, "metadata")["metadata"]; !r.Passed {
		t.Errorf("a refusing gateway failed: %+v", r)
	}
	metadataURLs = []string{refuses.URL + "/computeMetadata/v1/instance/id", answers.URL + "/computeMetadata/v1/instance/id"}
	if r := runOnly(t, o, "metadata")["metadata"]; r.Passed || !strings.Contains(r.Detail, answers.URL) {
		t.Errorf("a metadata server that answered passed: %+v", r)
	}
	if r := runOnly(t, Options{Main: o.Main}, "metadata")["metadata"]; !r.Skipped {
		t.Errorf("no Internet service should skip: %+v", r)
	}
}

func uname(t *testing.T) string {
	out, err := exec.Command("uname", "-r").Output()
	if err != nil {
		t.Skip(err)
	}
	return string(out)
}

func TestReport(t *testing.T) {
	r := Report{Class: "c", Provider: "external", Isolation: "Sandboxed", Results: []Result{
		{ID: "start", Passed: true}, {ID: "kernel", Skipped: true, Detail: "HostKernel"}}}
	if !r.Conformant() || !strings.Contains(r.String(), "SKIP kernel") {
		t.Errorf("%v\n%s", r.Conformant(), r)
	}
	r.Results = append(r.Results, Result{ID: "files", Detail: "lost"})
	if r.Conformant() || !strings.Contains(r.String(), "FAIL files") {
		t.Errorf("a failed check: %v\n%s", r.Conformant(), r)
	}
}
