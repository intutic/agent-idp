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
	"io"
	"log"
	"net"
	"net/http"
	"time"

	"golang.org/x/net/websocket"
)

// CodeModePort is where TrueForge's Code Mode client in a sandbox reaches NATS
// (ws://localhost:4444, its TFY sandbox default).
const CodeModePort = 4444

// NATSRelay is a sandbox's side of TrueForge Code Mode: the client TrueForge installs in the
// sandbox speaks NATS over a WebSocket to localhost, and the relay carries those bytes to the
// SandboxService's NATS on its plain port (Upstream), where a connection without credentials is
// the restricted sandbox user. NATS over a WebSocket is the same protocol in frames, so the
// relay reads nothing of it.
type NATSRelay struct {
	Upstream string
}

// Handler serves the relay's WebSocket (any path, any origin: it listens on localhost only).
func (r *NATSRelay) Handler() http.Handler {
	return websocket.Server{Handshake: func(*websocket.Config, *http.Request) error { return nil }, Handler: r.serve}
}

func (r *NATSRelay) serve(ws *websocket.Conn) {
	defer func() { _ = ws.Close() }()
	ws.PayloadType = websocket.BinaryFrame
	up, err := net.DialTimeout("tcp", r.Upstream, 10*time.Second)
	if err != nil {
		log.Printf("sandbox-exec: Code Mode relay: reaching NATS at %s: %v", r.Upstream, err)
		return
	}
	defer func() { _ = up.Close() }()
	go func() {
		defer func() { _ = up.Close() }()
		for {
			var frame []byte
			if err := websocket.Message.Receive(ws, &frame); err != nil {
				return
			}
			if _, err := up.Write(frame); err != nil {
				return
			}
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := up.Read(buf)
		if n > 0 {
			if err := websocket.Message.Send(ws, buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			if err != io.EOF {
				log.Printf("sandbox-exec: Code Mode relay: %v", err)
			}
			return
		}
	}
}
