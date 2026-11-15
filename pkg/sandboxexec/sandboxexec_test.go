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

package sandboxexec

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newDaemon(t *testing.T) (*Daemon, *httptest.Server) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir()) // macOS's /var is /private/var: pwd answers the latter
	if err != nil {
		t.Fatal(err)
	}
	d := &Daemon{Token: "tok", Workdir: dir, MaxUpload: 1024}
	srv := httptest.NewServer(d.Handler())
	t.Cleanup(srv.Close)
	return d, srv
}

func call(t *testing.T, srv *httptest.Server, path, token string, body []byte) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func run(t *testing.T, srv *httptest.Server, req ExecRequest) ExecResult {
	t.Helper()
	raw, _ := json.Marshal(req)
	resp := call(t, srv, "/exec", "tok", raw)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exec = %d", resp.StatusCode)
	}
	var res ExecResult
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		t.Fatal(err)
	}
	return res
}

func TestAToken(t *testing.T) {
	_, srv := newDaemon(t)
	for _, tok := range []string{"", "wrong"} {
		if resp := call(t, srv, "/exec", tok, []byte(`{"argv":["true"]}`)); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("token %q: %d", tok, resp.StatusCode)
		}
	}
}

func TestExecKeepsStdoutAndStderrApart(t *testing.T) {
	d, srv := newDaemon(t)
	if err := os.Mkdir(filepath.Join(d.Workdir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	res := run(t, srv, ExecRequest{Argv: []string{"sh", "-c", `echo out1; echo err >&2; echo out2; echo "$GREETING $(pwd)"; exit 3`},
		Cwd: "sub", Env: map[string]string{"GREETING": "hi"}, TimeoutSeconds: 10})
	if res.ExitCode != 3 || res.Stdout != "out1\nout2\nhi "+filepath.Join(d.Workdir, "sub")+"\n" || res.Stderr != "err\n" {
		t.Errorf("result = %+v", res)
	}
}

func TestExecKillsTheWholeCommandAtItsTimeout(t *testing.T) {
	d, srv := newDaemon(t)
	marker := filepath.Join(d.Workdir, "late")
	start := time.Now()
	res := run(t, srv, ExecRequest{Argv: []string{"sh", "-c", "sleep 30 & sleep 30; touch " + marker}, TimeoutSeconds: 1})
	if res.ExitCode != KilledExitCode || time.Since(start) > 10*time.Second {
		t.Errorf("result = %+v after %s", res, time.Since(start))
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Error("the command ran on past its timeout")
	}
}

func TestExecOfAMissingCommand(t *testing.T) {
	_, srv := newDaemon(t)
	if res := run(t, srv, ExecRequest{Argv: []string{"no-such-command-xyz"}, TimeoutSeconds: 5}); res.ExitCode != 127 {
		t.Errorf("result = %+v, want 127", res)
	}
}

func TestFiles(t *testing.T) {
	d, srv := newDaemon(t)
	if resp := call(t, srv, "/files?path=uploads/a.txt", "tok", []byte("hello")); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("upload = %d", resp.StatusCode)
	}
	if got, _ := os.ReadFile(filepath.Join(d.Workdir, "uploads", "a.txt")); string(got) != "hello" {
		t.Errorf("file = %q", got)
	}
	if resp := call(t, srv, "/files?path=../escape", "tok", []byte("x")); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("traversal = %d", resp.StatusCode)
	}
	if resp := call(t, srv, "/files?path=big", "tok", bytes.Repeat([]byte("x"), 2048)); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized = %d", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(d.Workdir, "big")); err == nil {
		t.Error("an oversized upload left a file")
	}
}

func TestReadFiles(t *testing.T) {
	d, srv := newDaemon(t)
	get := func(path, token string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/files?path="+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	_ = os.WriteFile(filepath.Join(d.Workdir, "out.txt"), []byte("result"), 0o644)
	_ = os.WriteFile(filepath.Join(d.Workdir, "big"), bytes.Repeat([]byte("x"), 2048), 0o644)
	if code, body := get("out.txt", "tok"); code != http.StatusOK || body != "result" {
		t.Errorf("read = %d %q", code, body)
	}
	for path, want := range map[string]int{"missing": http.StatusNotFound, "../etc/passwd": http.StatusBadRequest,
		"big": http.StatusRequestEntityTooLarge, ".": http.StatusBadRequest} {
		if code, _ := get(path, "tok"); code != want {
			t.Errorf("read %s = %d, want %d", path, code, want)
		}
	}
	if code, _ := get("out.txt", "wrong"); code != http.StatusUnauthorized {
		t.Errorf("a wrong token read = %d", code)
	}
}

func TestRunEndsWithItsContext(t *testing.T) {
	d := &Daemon{Token: "tok", Workdir: t.TempDir()}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	res, err := d.Run(ctx, ExecRequest{Argv: []string{"sleep", "30"}, TimeoutSeconds: 60})
	if err != nil || res.ExitCode != KilledExitCode {
		t.Errorf("res = %+v, err = %v", res, err)
	}
}
