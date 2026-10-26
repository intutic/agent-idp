#!/usr/bin/env python3
"""harness-agentcore: a sample image written to the AWS Bedrock AgentCore Runtime contract, the
`agentcore` class's own: an HTTP server on 8080 with GET /ping and POST /invocations.

What an AgentCore app looks like: it answers {"prompt": ...} with {"result": ...}, keeps the
conversation of each AgentCore session (X-Amzn-Bedrock-AgentCore-Runtime-Session-Id), and calls
the platform's model with the session header it is called with, offering the agent's bound tools
(arc_shim's clients). The platform's bridge, arc-agentcore (images/harness-agentcore-bridge), runs
beside it and serves the Agent Runtime Contract; an AgentCore image of your own takes this one's
place in a HarnessClass of its own (docs/guides/byo-harness.md).
"""

import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import arc_shim

AGENTCORE_SESSION = "X-Amzn-Bedrock-AgentCore-Runtime-Session-Id"
PORT = 8080
_HISTORY_TURNS = 50

rt = arc_shim.Runtime.from_env("You are a helpful assistant running on the AgentCore Runtime contract. Answer concisely.")
_conversations: dict[str, list[dict]] = {}
_lock = threading.Lock()


def answer(prompt: str, conversation: str, session: str) -> str:
    """The model's answer to prompt in conversation, its usage attributed to session."""
    with _lock:
        history = list(_conversations.get(conversation, []))
    messages = [{"role": "system", "content": rt.system_message}, *history, {"role": "user", "content": prompt}]
    text = arc_shim.openai_chat_with_tools(rt, messages, session)
    if conversation:
        with _lock:
            turns = _conversations.setdefault(conversation, [])
            turns += [{"role": "user", "content": prompt}, {"role": "assistant", "content": text}]
            del turns[:-2 * _HISTORY_TURNS]
    return text


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def _send(self, status: int, body: dict) -> None:
        raw = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):  # noqa: N802
        if self.path == "/ping":
            return self._send(200, {"status": "Healthy"})
        self._send(404, {"error": "not found"})

    def do_POST(self):  # noqa: N802
        if self.path != "/invocations":
            return self._send(404, {"error": "not found"})
        try:
            body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
        except ValueError:
            return self._send(400, {"error": "the body is not JSON"})
        prompt = body.get("prompt") if isinstance(body, dict) else None
        if not isinstance(prompt, str):
            return self._send(400, {"error": 'the body has no "prompt"'})
        try:
            text = answer(prompt, self.headers.get(AGENTCORE_SESSION, ""), self.headers.get(arc_shim.SESSION_HEADER, ""))
        except Exception as e:  # noqa: BLE001 - the caller sees the failure, as AgentCore apps report one
            return self._send(500, {"error": str(e)})
        self._send(200, {"result": text})


if __name__ == "__main__":
    print(f"harness-agentcore: listening on :{PORT} (model '{rt.model_name}' at '{rt.model_base_url}')", flush=True)
    ThreadingHTTPServer(("", PORT), Handler).serve_forever()
