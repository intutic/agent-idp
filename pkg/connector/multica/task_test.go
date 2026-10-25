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

package multica

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

// claimed is a task as the server hands it to a client that announces no capabilities
// (multica-runtime-protocol.md, "The second run").
const claimed = `{"id":"t2","issue_id":"i1","issue_identifier":"OBSE-1","thread_name":"Observe","kind":"comment",
"trigger_comment_content":"Follow-up: also check the README.","trigger_author_name":"observer",
"repos":[{"url":"https://github.com/octocat/Hello-World","description":"observation repo"}],
"agent":{"id":"a1","name":"obs2","instructions":"Answer briefly.","custom_env":{"OBS_VAR":"hello"},"custom_args":["--obs-flag"],
"mcp_config":{"mcpServers":{"docs":{"type":"http","url":"https://mcp.example.com/mcp","headers":{"X-Obs":"1"}},"local":{"type":"stdio","command":"x"}}},
"skills":[{"id":"","name":"Multica Platform","content":"---\nname: multica-platform\ndescription: \"Use for Multica actions.\"\n---\nbody",
"files":[{"path":"references/issues.md","content":"issues"},{"path":"../escape","content":"no"}]}]}}`

func TestPromptAndTaskData(t *testing.T) {
	var task Task
	if err := json.Unmarshal([]byte(claimed), &task); err != nil {
		t.Fatal(err)
	}
	p := Prompt(&task, &Issue{Title: "Observe", Description: "Read OBS_VAR."})
	for _, want := range []string{"Answer briefly.", "Issue OBSE-1: Observe", "A new comment on the issue, from observer:\nFollow-up: also check the README.",
		"- multica-platform: Use for Multica actions.", "- https://github.com/octocat/Hello-World (observation repo)"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
	data := TaskData(&task, false)[TaskKey].(map[string]any)
	files := data["files"].([]any)
	if len(files) != 2 || files[0].(map[string]any)["path"] != ".skills/multica-platform/SKILL.md" ||
		files[1].(map[string]any)["path"] != ".skills/multica-platform/references/issues.md" {
		t.Errorf("files %v (a path that leaves its skill is dropped)", files)
	}
	if data["env"].(map[string]any)["OBS_VAR"] != "hello" || len(data["repos"].([]any)) != 1 {
		t.Errorf("data %v", data)
	}
	if _, ok := data["tools"]; ok {
		t.Error("MCP servers handed on without allowRemoteMCP")
	}
	tools := TaskData(&task, true)[TaskKey].(map[string]any)["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["url"] != "https://mcp.example.com/mcp" {
		t.Errorf("tools %v (only the remote server)", tools)
	}
	if TaskData(&Task{}, true) != nil {
		t.Error("a task with nothing to hand on has a data part")
	}
}

func TestWakeClaimsWhenTheServerSaysSo(t *testing.T) {
	var gotAuth, gotQuery string
	srv := httptest.NewServer(websocket.Server{Handshake: func(_ *websocket.Config, r *http.Request) error {
		gotAuth, gotQuery = r.Header.Get("Authorization"), r.URL.RawQuery
		return nil
	}, Handler: func(ws *websocket.Conn) {
		_ = websocket.Message.Send(ws, `{"type":"daemon:heartbeat_ack","payload":{}}`)
		_ = websocket.Message.Send(ws, `{"type":"daemon:task_available","payload":{"runtime_id":"r1"}}`)
		time.Sleep(time.Second)
	}})
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	woke := make(chan struct{}, 4)
	go (&Client{BaseURL: srv.URL, Token: "pat"}).Wake(ctx, []string{"r1", "r2"}, func() { woke <- struct{}{} })
	select {
	case <-woke:
	case <-ctx.Done():
		t.Fatal("no wake")
	}
	if gotAuth != "Bearer pat" || gotQuery != "runtime_ids=r1%2Cr2" {
		t.Errorf("dialled with %q %q", gotAuth, gotQuery)
	}
}
