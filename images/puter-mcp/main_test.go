package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakePuter records each call and answers like Puter's file API.
type fakePuter struct {
	calls []map[string]any
}

func (f *fakePuter) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "api.puter.test" || r.Header.Get("Authorization") != "Bearer puter-tok" {
			t.Errorf("host %q auth %q", r.Host, r.Header.Get("Authorization"))
		}
		call := map[string]any{"method": r.Method, "path": r.URL.Path, "query": r.URL.Query().Get("path")}
		if r.Body != nil {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			call["body"] = body
		}
		f.calls = append(f.calls, call)
		switch r.URL.Path {
		case "/fs/readdir":
			_, _ = io.WriteString(w, `[{"name":"notes.txt","is_dir":false,"size":5},{"name":"sub","is_dir":true,"size":0}]`)
		case "/fs/read":
			_, _ = io.WriteString(w, "hello")
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	})
}

func newTools(t *testing.T) (puterTools, *fakePuter) {
	t.Helper()
	f := &fakePuter{}
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("puter-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return puterTools{api: srv.URL, host: "api.puter.test", tokenFile: tok, root: "/alice/Documents/agents", client: srv.Client()}, f
}

func TestResolveConfinesToRoot(t *testing.T) {
	tools, _ := newTools(t)
	for in, want := range map[string]string{
		"":             "/alice/Documents/agents",
		"a.txt":        "/alice/Documents/agents/a.txt",
		"/a/b.txt":     "/alice/Documents/agents/a/b.txt",
		"sub/../a.txt": "/alice/Documents/agents/a.txt",
	} {
		if got, err := tools.resolve(in); err != nil || got != want {
			t.Errorf("resolve(%q) = %q %v, want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"..", "../bob/secret", "/../x", "a/../../x", "x\x00y"} {
		if got, err := tools.resolve(bad); err == nil {
			t.Errorf("resolve(%q) = %q, want a refusal", bad, got)
		}
	}
}

func TestToolsCallPutersFileAPI(t *testing.T) {
	tools, f := newTools(t)
	ctx := context.Background()
	out, isErr, rpcErr := tools.call(ctx, nil, "list_files", map[string]any{"path": ""})
	if isErr || rpcErr != nil || !strings.Contains(out, "notes.txt\tfile\t5") || !strings.Contains(out, "sub\tfolder") {
		t.Fatalf("list_files: %q %v %v", out, isErr, rpcErr)
	}
	if out, _, _ := tools.call(ctx, nil, "read_file", map[string]any{"path": "notes.txt"}); out != "hello" {
		t.Errorf("read_file: %q", out)
	}
	if _, isErr, _ := tools.call(ctx, nil, "write_file", map[string]any{"path": "reports/today.md", "content": "# hi"}); isErr {
		t.Fatal("write_file failed")
	}
	if _, isErr, _ := tools.call(ctx, nil, "move", map[string]any{"from": "reports/today.md", "to": "archive/old.md"}); isErr {
		t.Fatal("move failed")
	}
	if _, isErr, _ := tools.call(ctx, nil, "delete", map[string]any{"path": "archive"}); isErr {
		t.Fatal("delete failed")
	}
	want := []string{"POST /fs/readdir", "GET /fs/read", "POST /fs/mkdir", "POST /fs/write", "POST /fs/move", "POST /fs/delete"}
	if len(f.calls) != len(want) {
		t.Fatalf("calls %v", f.calls)
	}
	for i, c := range f.calls {
		if got := c["method"].(string) + " " + c["path"].(string); got != want[i] {
			t.Errorf("call %d = %s, want %s", i, got, want[i])
		}
	}
	if q := f.calls[1]["query"]; q != "/alice/Documents/agents/notes.txt" {
		t.Errorf("read path %v", q)
	}
	if b := f.calls[2]["body"].(map[string]any); b["path"] != "/alice/Documents/agents/reports" || b["create_missing_parents"] != true {
		t.Errorf("mkdir body %v", b)
	}
	if b := f.calls[3]["body"].(map[string]any); b["fileContent"] != "# hi" || b["fileMetadata"].(map[string]any)["path"] != "/alice/Documents/agents/reports/today.md" {
		t.Errorf("write body %v", b)
	}
	if b := f.calls[4]["body"].(map[string]any); b["source"] != "/alice/Documents/agents/reports/today.md" ||
		b["destination"] != "/alice/Documents/agents/archive" || b["new_name"] != "old.md" {
		t.Errorf("move body %v", b)
	}
	if b := f.calls[5]["body"].(map[string]any); b["path"] != "/alice/Documents/agents/archive" || b["recursive"] != true {
		t.Errorf("delete body %v", b)
	}
}

func TestToolsRefuseLeavingTheRoot(t *testing.T) {
	tools, f := newTools(t)
	ctx := context.Background()
	for _, c := range []struct {
		name string
		args map[string]any
	}{
		{"read_file", map[string]any{"path": "../bob/secret.txt"}},
		{"write_file", map[string]any{"path": "../../etc/x", "content": "x"}},
		{"move", map[string]any{"from": "a.txt", "to": "../a.txt"}},
		{"delete", map[string]any{"path": ""}},
		// The folder itself: a write over it, or a move beside it into its parent.
		{"write_file", map[string]any{"path": "", "content": "x"}},
		{"write_file", map[string]any{"path": ".", "content": "x"}},
		{"move", map[string]any{"from": "a.txt", "to": ""}},
		{"move", map[string]any{"from": "a.txt", "to": "/"}},
	} {
		out, isErr, rpcErr := tools.call(ctx, nil, c.name, c.args)
		if !isErr || rpcErr != nil {
			t.Errorf("%s %v = %q, want a tool error", c.name, c.args, out)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("Puter was called for a refused path: %v", f.calls)
	}
}
