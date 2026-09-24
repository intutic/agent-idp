#!/usr/bin/env python3
"""harness-claudecode is Agent-IDP's second reference BYO harness (M15/D14) — a demo
vehicle proving the AGENTIDP_* env contract and A2A protocol surface (see
pkg/harness/contract.go's doc for the canonical ground truth) are genuinely runtime-
agnostic, not just implementable in this project's own language (Go, images/harness-echo).
Standard library only, matching harness-echo's zero-dependency ethos.

Unlike harness-echo (stateless, single-turn echo), this harness keeps a per-contextId
conversation history in process memory and replays the full history on every call — the
point being to actually exercise why M15's gateway-minted AgentSession/contextId
continuity matters: two message/send calls sharing a contextId get a coherent multi-turn
reply, not two independent ones. History is process-lifetime only (this pod is per-agent
and ephemeral, same tradeoff every sandboxed harness already makes for state).

A2A protocol surface (see pkg/harness/contract.go):
  - GET /.well-known/agent-card.json - an AgentCard document; also this pod's readiness
    probe, so it must return 200 once the process is up regardless of model reachability.
    Includes "url" set to AGENTIDP_A2A_URL when that env var is set (required for
    agentgateway's native A2A backend to rewrite the card correctly).
  - POST / - a JSON-RPC 2.0 request, method "message/send", params.message.parts[] with
    kind "text" entries concatenated as the prompt, and an optional params.message.contextId
    used as the conversation-history key. Responds with
    {"jsonrpc":"2.0","id":<echoed>,"result":{"kind":"message","messageId":<uuid>,
    "parts":[{"kind":"text","text":<reply>}],"role":"agent"}}.

On each message/send call, this harness makes exactly one OpenAI-compatible chat-completion
request to AGENTIDP_MODEL_BASE_URL with a coding-assistant system prompt plus the
contextId's accumulated history, and returns the model's reply as the A2A result.

M16/D17: forwards the inbound request's SESSION_HEADER (if set — see
pkg/harness/contract.go's SessionHeader doc for the full contract) onto the outbound model
call unchanged, so guardian can attribute usage to the right AgentSession. Hardcoded rather
than imported for the same self-contained-module reason AGENTIDP_* above is read from
os.environ directly rather than through a shared package.
"""

import json
import os
import threading
import urllib.error
import urllib.request
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = 8080

# SESSION_HEADER mirrors pkg/harness.SessionHeader's value — see that constant's doc for the
# full M16/D17 propagation contract this harness implements below. HTTP header names are
# case-insensitive; BaseHTTPRequestHandler's self.headers (an email.message.Message) already
# does case-insensitive lookups, so the exact casing here only matters for the outbound
# urllib.request.Request call, which sends it verbatim.
SESSION_HEADER = "X-AgentIDP-Session"

MODEL_BASE_URL = os.environ.get("AGENTIDP_MODEL_BASE_URL", "")
MODEL_NAME = os.environ.get("AGENTIDP_MODEL_NAME", "")
A2A_URL = os.environ.get("AGENTIDP_A2A_URL", "")

DEFAULT_SYSTEM_MESSAGE = (
    "You are harness-claudecode, Agent-IDP's reference multi-turn BYO coding-assistant "
    "harness. Answer concisely; when asked to write code, reply with exactly one fenced "
    "code block and a one-line explanation."
)
SYSTEM_MESSAGE = os.environ.get("AGENTIDP_SYSTEM_MESSAGE") or DEFAULT_SYSTEM_MESSAGE

# _histories maps contextId -> a list of {"role", "content"} turns. Only populated for
# calls that supply a contextId (per-request calls with none stay stateless single-turn,
# same limitation any stateless harness has — there's no reliable key to store them under
# before the gateway's session broker mints one, and by the time the response carries it
# back to the client the request has already been answered).
_histories = {}
_histories_lock = threading.Lock()


def new_id():
    return str(uuid.uuid4())


def build_agent_card():
    card = {
        "name": "harness-claudecode",
        "description": (
            "Agent-IDP reference BYO coding-assistant harness: multi-turn, "
            "session-aware, implemented in Python to demonstrate the harness contract "
            "is language-agnostic (see images/harness-echo for the Go reference)."
        ),
        "version": "0.1.0",
        "capabilities": {"streaming": True},  # ARC-9: message/stream is served
        "defaultInputModes": ["text"],
        "defaultOutputModes": ["text"],
        "skills": [],
    }
    if A2A_URL:
        card["url"] = A2A_URL
    return card


def call_model(messages, session_id=""):
    if not MODEL_BASE_URL:
        raise RuntimeError("AGENTIDP_MODEL_BASE_URL is not set")
    body = json.dumps({"model": MODEL_NAME, "messages": messages}).encode()
    headers = {"Content-Type": "application/json"}
    if session_id:
        headers[SESSION_HEADER] = session_id
    req = urllib.request.Request(
        MODEL_BASE_URL.rstrip("/") + "/chat/completions",
        data=body,
        headers=headers,
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            payload = json.loads(resp.read())
    except urllib.error.HTTPError as e:
        raise RuntimeError(f"model endpoint returned {e.code}: {e.read().decode(errors='replace')}") from e
    except urllib.error.URLError as e:
        raise RuntimeError(f"model endpoint unreachable: {e.reason}") from e
    choices = payload.get("choices") or []
    if not choices:
        raise RuntimeError("model response had no choices")
    return choices[0]["message"]["content"]


def handle_message_send(req_id, params, session_id=""):
    message = (params or {}).get("message") or {}
    parts = message.get("parts") or []
    prompt = "".join(p.get("text", "") for p in parts if p.get("kind") == "text")
    context_id = message.get("contextId") or None

    turn = {"role": "user", "content": prompt}
    if context_id:
        with _histories_lock:
            history = _histories.setdefault(context_id, [])
            history.append(turn)
            messages = [{"role": "system", "content": SYSTEM_MESSAGE}] + list(history)
    else:
        messages = [{"role": "system", "content": SYSTEM_MESSAGE}, turn]

    reply = call_model(messages, session_id)

    if context_id:
        with _histories_lock:
            _histories[context_id].append({"role": "assistant", "content": reply})

    return {
        "jsonrpc": "2.0",
        "id": req_id,
        "result": {
            "kind": "message",
            "messageId": new_id(),
            "role": "agent",
            "contextId": context_id,  # ARC §3: return the contextId we were given
            "parts": [{"kind": "text", "text": reply}],
        },
    }


def stream_frames(response):
    """ARC-9: the three-event server-sent stream for one reply — a Task in state submitted, one
    artifact-update carrying the reply, and a final status-update completed, each a JSON-RPC 2.0
    response echoing the request id."""
    req_id, result = response["id"], response["result"]
    task_id, context_id = new_id(), result.get("contextId")
    events = [
        {"kind": "task", "id": task_id, "contextId": context_id, "status": {"state": "submitted"}},
        {"kind": "artifact-update", "taskId": task_id, "contextId": context_id, "lastChunk": True,
         "artifact": {"artifactId": new_id(), "parts": result["parts"]}},
        {"kind": "status-update", "taskId": task_id, "contextId": context_id, "final": True,
         "status": {"state": "completed", "message": result}},
    ]
    return [{"jsonrpc": "2.0", "id": req_id, "result": ev} for ev in events]


def jsonrpc_error(req_id, code, message):
    return {"jsonrpc": "2.0", "id": req_id, "error": {"code": code, "message": message}}


class Handler(BaseHTTPRequestHandler):
    server_version = "harness-claudecode/0.1"

    def _write_json(self, status, payload):
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _write_sse(self, frames):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()
        for frame in frames:
            self.wfile.write(b"data: " + json.dumps(frame).encode() + b"\n\n")
            self.wfile.flush()

    def do_GET(self):
        if self.path in ("/healthz", "/readyz"):
            self.send_response(200)
            self.send_header("Content-Length", "2")
            self.end_headers()
            self.wfile.write(b"ok")
            return
        if self.path == "/.well-known/agent-card.json":
            self._write_json(200, build_agent_card())
            return
        self.send_response(404)
        self.end_headers()

    def do_POST(self):
        length = int(self.headers.get("Content-Length", 0))
        raw = self.rfile.read(length) if length else b""
        try:
            req = json.loads(raw)
        except json.JSONDecodeError as e:
            self._write_json(200, jsonrpc_error(None, -32700, f"parse error: {e}"))
            return

        req_id = req.get("id")
        method = req.get("method")
        if method not in ("message/send", "message/stream"):
            self._write_json(200, jsonrpc_error(req_id, -32601, f"method not found: {method}"))
            return

        session_id = self.headers.get(SESSION_HEADER, "")
        try:
            response = handle_message_send(req_id, req.get("params"), session_id)
        except Exception as e:  # noqa: BLE001 - JSON-RPC error surface, not a crash
            self._write_json(200, jsonrpc_error(req_id, -32000, f"model call failed: {e}"))
            return
        if method == "message/stream":
            self._write_sse(stream_frames(response))
            return
        self._write_json(200, response)

    def log_message(self, fmt, *args):  # noqa: A003 - stdlib override
        print(f"harness-claudecode: {self.address_string()} - {fmt % args}")


def main():
    print(f'harness-claudecode listening on :{PORT} (model base URL: "{MODEL_BASE_URL}")')
    ThreadingHTTPServer(("", PORT), Handler).serve_forever()


if __name__ == "__main__":
    main()
