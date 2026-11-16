// Command puter-mcp gives agents a user's Puter files as MCP tools (MCP 2026-07-28, mcpwire.go):
// list_files, read_file, write_file, make_dir, move and delete. Every path is relative to
// PUTER_ROOT, an absolute Puter path (/alice/Documents/agents); one that leaves it is refused. It
// calls Puter's own file API, the one puter.js calls, with a Puter access token.
//
//	PUTER_API_URL     Puter's address inside the cluster (http://puter.puter.svc:4100)
//	PUTER_API_HOST    the Host Puter's API answers on (api.<domain>)
//	PUTER_TOKEN_FILE  a file holding the user's Puter access token
//	PUTER_ROOT        the absolute Puter path the tools are confined to
//	PUTER_MCP_TOKEN   when set, the bearer every MCP call must present (the ToolBinding's credential)
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"
)

// maxRead bounds a file the read_file tool returns: the model sees it whole.
const maxRead = 1 << 20

type puterTools struct {
	api, host, tokenFile, root string
	client                     *http.Client
}

func pathArg(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func (puterTools) list() []map[string]any {
	obj := func(props map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": required}
	}
	rel := "a path relative to the agents' folder"
	return []map[string]any{
		{"name": "list_files", "description": "Lists a folder's entries (name, whether it is a folder, size).",
			"inputSchema": obj(map[string]any{"path": pathArg(rel + "; empty for the folder itself")})},
		{"name": "read_file", "description": "Reads a text file (at most 1 MiB).", "inputSchema": obj(map[string]any{"path": pathArg(rel)}, "path")},
		{"name": "write_file", "description": "Writes a text file, replacing it if it exists; missing folders are made.",
			"inputSchema": obj(map[string]any{"path": pathArg(rel), "content": map[string]any{"type": "string"}}, "path", "content")},
		{"name": "make_dir", "description": "Makes a folder and any missing parents.", "inputSchema": obj(map[string]any{"path": pathArg(rel)}, "path")},
		{"name": "move", "description": "Moves or renames a file or folder.",
			"inputSchema": obj(map[string]any{"from": pathArg(rel), "to": pathArg(rel + ", the new path")}, "from", "to")},
		{"name": "delete", "description": "Deletes a file or a folder with everything in it.", "inputSchema": obj(map[string]any{"path": pathArg(rel)}, "path")},
	}
}

// resolve turns a tool's path into an absolute Puter path under root, refusing one that leaves it.
func (t puterTools) resolve(p string) (string, error) {
	clean := path.Clean("/" + strings.TrimPrefix(p, "/"))
	if strings.Contains(p, "\x00") || strings.HasPrefix(path.Clean(strings.TrimPrefix(p, "/")), "..") {
		return "", fmt.Errorf("path %q leaves the agents' folder", p)
	}
	return path.Join(t.root, clean), nil
}

func (t puterTools) call(ctx context.Context, _ *http.Request, name string, args map[string]any) (string, bool, *jsonRPCError) {
	str := func(k string) string { s, _ := args[k].(string); return s }
	var out string
	var err error
	switch name {
	case "list_files":
		out, err = t.listFiles(ctx, str("path"))
	case "read_file":
		out, err = t.readFile(ctx, str("path"))
	case "write_file":
		out, err = t.writeFile(ctx, str("path"), str("content"))
	case "make_dir":
		out, err = t.mutate(ctx, "/fs/mkdir", str("path"), func(p string) map[string]any {
			return map[string]any{"path": p, "create_missing_parents": true}
		})
	case "delete":
		out, err = t.mutate(ctx, "/fs/delete", str("path"), func(p string) map[string]any {
			return map[string]any{"path": p, "recursive": true}
		})
	case "move":
		out, err = t.move(ctx, str("from"), str("to"))
	default:
		return "", false, &jsonRPCError{Code: -32602, Message: fmt.Sprintf("unknown tool %q", name)}
	}
	if err != nil {
		return err.Error(), true, nil
	}
	return out, false, nil
}

func (t puterTools) do(ctx context.Context, method, endpoint string, query url.Values, body any) ([]byte, error) {
	token, err := os.ReadFile(t.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("reading the Puter token: %w", err)
	}
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(raw)
	}
	u := strings.TrimSuffix(t.api, "/") + endpoint
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	req.Host = t.host
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling Puter: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxRead+1))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("puter answered %d: %s", resp.StatusCode, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func (t puterTools) listFiles(ctx context.Context, p string) (string, error) {
	abs, err := t.resolve(p)
	if err != nil {
		return "", err
	}
	raw, err := t.do(ctx, http.MethodPost, "/fs/readdir", nil, map[string]any{"path": abs})
	if err != nil {
		return "", err
	}
	var entries []struct {
		Name  string `json:"name"`
		IsDir bool   `json:"is_dir"`
		Size  int64  `json:"size"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return "", fmt.Errorf("reading Puter's listing: %w", err)
	}
	var b strings.Builder
	for _, e := range entries {
		kind := "file"
		if e.IsDir {
			kind = "folder"
		}
		fmt.Fprintf(&b, "%s\t%s\t%d\n", e.Name, kind, e.Size)
	}
	if b.Len() == 0 {
		return "(empty)", nil
	}
	return b.String(), nil
}

func (t puterTools) readFile(ctx context.Context, p string) (string, error) {
	abs, err := t.resolve(p)
	if err != nil {
		return "", err
	}
	raw, err := t.do(ctx, http.MethodGet, "/fs/read", url.Values{"path": {abs}}, nil)
	if err != nil {
		return "", err
	}
	if len(raw) > maxRead {
		return "", fmt.Errorf("%s is larger than 1 MiB", p)
	}
	return string(raw), nil
}

func (t puterTools) writeFile(ctx context.Context, p, content string) (string, error) {
	abs, err := t.resolve(p)
	if err != nil {
		return "", err
	}
	if abs == t.root {
		return "", fmt.Errorf("write_file needs a file path inside the agents' folder, not the folder itself")
	}
	if dir := path.Dir(abs); dir != t.root {
		if _, err := t.do(ctx, http.MethodPost, "/fs/mkdir", nil, map[string]any{"path": dir, "create_missing_parents": true}); err != nil &&
			!strings.Contains(err.Error(), "already exists") && !strings.Contains(err.Error(), "item_with_same_name_exists") {
			return "", err
		}
	}
	_, err = t.do(ctx, http.MethodPost, "/fs/write", nil, map[string]any{
		"fileMetadata": map[string]any{"path": abs, "size": len(content), "contentType": "text/plain"},
		"fileContent":  content, "encoding": "utf8", "overwrite": true})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(content), p), nil
}

func (t puterTools) mutate(ctx context.Context, endpoint, p string, body func(string) map[string]any) (string, error) {
	abs, err := t.resolve(p)
	if err != nil {
		return "", err
	}
	if abs == t.root && endpoint == "/fs/delete" {
		return "", fmt.Errorf("the agents' folder itself cannot be deleted")
	}
	if _, err := t.do(ctx, http.MethodPost, endpoint, nil, body(abs)); err != nil {
		return "", err
	}
	return "done: " + p, nil
}

func (t puterTools) move(ctx context.Context, from, to string) (string, error) {
	src, err := t.resolve(from)
	if err != nil {
		return "", err
	}
	dst, err := t.resolve(to)
	if err != nil {
		return "", err
	}
	if src == t.root {
		return "", fmt.Errorf("the agents' folder itself cannot be moved")
	}
	if dst == t.root {
		// The destination is a new path inside the folder; the folder itself would put it beside it.
		return "", fmt.Errorf("move needs a path inside the agents' folder to move %q to", from)
	}
	if _, err := t.do(ctx, http.MethodPost, "/fs/move", nil, map[string]any{
		"source": src, "destination": path.Dir(dst), "new_name": path.Base(dst)}); err != nil {
		return "", err
	}
	return fmt.Sprintf("moved %s to %s", from, to), nil
}

func main() {
	t := puterTools{api: os.Getenv("PUTER_API_URL"), host: os.Getenv("PUTER_API_HOST"), tokenFile: os.Getenv("PUTER_TOKEN_FILE"),
		root: path.Clean(os.Getenv("PUTER_ROOT")), client: &http.Client{Timeout: 60 * time.Second}}
	if t.api == "" || t.host == "" || t.tokenFile == "" || !path.IsAbs(t.root) || t.root == "/" {
		log.Fatal("puter-mcp: PUTER_API_URL, PUTER_API_HOST, PUTER_TOKEN_FILE and an absolute PUTER_ROOT (not /) must be set")
	}
	required := os.Getenv("PUTER_MCP_TOKEN")
	server := mcpServer{name: "puter-mcp", version: "0.1.0", tools: t}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if required != "" && r.Header.Get("Authorization") != "Bearer "+required {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		server.ServeHTTP(w, r)
	})
	log.Printf("puter-mcp on :8080, files under %s", t.root)
	srv := &http.Server{Addr: ":8080", Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
