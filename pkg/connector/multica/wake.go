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
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/websocket"
)

// frameTaskAvailable is the frame the server sends when a runtime has work to claim
// (multica-runtime-protocol.md, "Staying connected").
const frameTaskAvailable = "daemon:task_available"

// Wake listens on the server's runtime WebSocket (GET /api/daemon/ws?runtime_ids=...) and
// calls available whenever the server says one of the runtimes has a task, so the claim does
// not wait for the next poll. A dropped connection is dialled again; the poll goes on meanwhile.
// It returns when ctx ends.
func (c *Client) Wake(ctx context.Context, runtimeIDs []string, available func()) {
	wait := time.Second
	for ctx.Err() == nil {
		err := c.listen(ctx, runtimeIDs, available)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			wait = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, time.Minute)
	}
}

func (c *Client) listen(ctx context.Context, runtimeIDs []string, available func()) error {
	base, err := url.Parse(strings.TrimSuffix(c.BaseURL, "/"))
	if err != nil {
		return err
	}
	ws := *base
	ws.Scheme = map[string]string{"https": "wss", "http": "ws"}[base.Scheme]
	ws.Path += "/api/daemon/ws"
	ws.RawQuery = url.Values{"runtime_ids": {strings.Join(runtimeIDs, ",")}}.Encode()
	cfg, err := websocket.NewConfig(ws.String(), base.String())
	if err != nil {
		return err
	}
	cfg.Header = http.Header{"Authorization": {"Bearer " + c.Token}}
	conn, err := cfg.DialContext(ctx)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	defer func() { _ = conn.Close() }()
	for {
		var frame struct {
			Type string `json:"type"`
		}
		var raw []byte
		if err := websocket.Message.Receive(conn, &raw); err != nil {
			return err
		}
		if json.Unmarshal(raw, &frame) == nil && frame.Type == frameTaskAvailable {
			available()
		}
	}
}
