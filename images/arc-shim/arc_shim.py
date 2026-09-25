#!/usr/bin/env python3
"""arc-shim is the Agent Runtime Contract server every Agent-IDP catalog harness image is
built on (docs/spec/agent-runtime-contract.md; pkg/harness/contract.go is the Go ground truth).

A harness image is this file plus an adapter: a Python object with a `reply` method that turns
a prompt (and the conversation so far) into the agent's text, using whatever framework the
image is about — LangGraph, CrewAI, AutoGen, Google ADK, Microsoft Agent Framework, or a coding
agent driven through its CLI. Everything the contract asks for lives here, once:

  - GET /.well-known/agent-card.json (and /agent.json): the AgentCard, with `url` set to
    AGENTIDP_A2A_URL, `capabilities.streaming: true` (ARC-9) and the adapter's skills. Also the
    readiness probe, so it answers before the model is reachable. (ARC-1..4)
  - POST /: JSON-RPC 2.0. message/send answers one `message` result; message/stream answers
    text/event-stream with a task, an artifact-update and a final status-update, each a
    JSON-RPC response echoing the request id (ARC-5, 6, 9). Unknown method → -32601, malformed
    request → -32700 (ARC-7, 8). The request's contextId is echoed on every result (ARC §3) and
    keys a per-contextId conversation history the adapter receives on every turn.
  - Environment: AGENTIDP_MODEL_BASE_URL, AGENTIDP_MODEL_NAME, AGENTIDP_SYSTEM_MESSAGE,
    AGENTIDP_A2A_URL, and TOOL_<NAME>_URL / TOOL_<NAME>_TOKEN for every bound tool (Runtime).
  - The inbound X-AgentIDP-Session header is handed to the adapter and, through
    `Runtime.model_headers`, forwarded on model calls so the guardian attributes usage to the
    session (M16/D17).

Standard library only: an adapter brings its own framework, the shim brings none.
"""

from __future__ import annotations

import json
import os
import re
import sys
import threading
import traceback
import urllib.error
import urllib.request
import uuid
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Callable, Optional

PORT = int(os.environ.get("PORT", "8080"))
SESSION_HEADER = "X-AgentIDP-Session"
_TOOL_ENV = re.compile(r"^TOOL_([A-Z0-9_]+)_(URL|TOKEN)$")


@dataclass
class Tool:
    """One bound tool from TOOL_<NAME>_URL / TOOL_<NAME>_TOKEN (pkg/harness.BuildEnv)."""

    name: str
    url: str
    token: str = ""


@dataclass
class Runtime:
    """The contract's environment, read once at start."""

    model_base_url: str = ""
    model_name: str = ""
    system_message: str = ""
    a2a_url: str = ""
    tools: dict[str, Tool] = field(default_factory=dict)

    @classmethod
    def from_env(cls, default_system_message: str = "") -> "Runtime":
        rt = cls(
            model_base_url=os.environ.get("AGENTIDP_MODEL_BASE_URL", "").rstrip("/"),
            model_name=os.environ.get("AGENTIDP_MODEL_NAME", ""),
            system_message=os.environ.get("AGENTIDP_SYSTEM_MESSAGE") or default_system_message,
            a2a_url=os.environ.get("AGENTIDP_A2A_URL", ""),
        )
        for key, value in os.environ.items():
            m = _TOOL_ENV.match(key)
            if not m:
                continue
            name, kind = m.group(1).lower(), m.group(2)
            tool = rt.tools.setdefault(name, Tool(name=name, url=""))
            if kind == "URL":
                tool.url = value
            else:
                tool.token = value
        return rt

    @property
    def api_key(self) -> str:
        """The model API key a framework client wants. The platform never hands a harness a
        real credential — the guardian in front of the model swaps its own in — so any
        non-empty string does; frameworks refuse an empty one."""
        return os.environ.get("AGENTIDP_MODEL_API_KEY", "harness-has-no-credential")

    def model_headers(self, session_id: str) -> dict[str, str]:
        """Headers a model call should carry: the session, for usage attribution."""
        return {SESSION_HEADER: session_id} if session_id else {}


def openai_chat(rt: Runtime, messages: list[dict], session_id: str = "", timeout: float = 120.0) -> str:
    """One OpenAI-compatible chat completion against the runtime's model, for adapters that
    need nothing more than the model (and as the fallback the framework adapters use when a
    framework cannot be pointed at a base URL)."""
    if not rt.model_base_url:
        raise RuntimeError("AGENTIDP_MODEL_BASE_URL is not set")
    body = json.dumps({"model": rt.model_name, "messages": messages}).encode()
    headers = {"Content-Type": "application/json", "Authorization": "Bearer " + rt.api_key}
    headers.update(rt.model_headers(session_id))
    req = urllib.request.Request(rt.model_base_url + "/chat/completions", data=body, headers=headers, method="POST")
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            payload = json.loads(resp.read())
    except urllib.error.HTTPError as e:
        raise RuntimeError(f"model endpoint returned {e.code}: {e.read().decode(errors='replace')[:300]}") from e
    except urllib.error.URLError as e:
        raise RuntimeError(f"model endpoint unreachable: {e.reason}") from e
    choices = payload.get("choices") or []
    if not choices:
        raise RuntimeError("model response had no choices")
    return choices[0]["message"]["content"] or ""


class Adapter:
    """What an image implements. Subclass and override `reply`; set the class attributes for
    the card. `history` is the contextId's prior turns as {"role", "content"} dicts (user and
    agent alternating), never including the current prompt."""

    name = "arc-shim"
    description = "An Agent Runtime Contract harness."
    version = "0.1.0"
    skills: list[dict] = []

    def __init__(self, rt: Runtime):
        self.rt = rt

    def reply(self, prompt: str, history: list[dict], session_id: str, context_id: str) -> str:  # noqa: ARG002
        raise NotImplementedError

    def card(self) -> dict:
        card = {
            "name": self.name,
            "description": self.description,
            "version": self.version,
            "protocolVersion": "0.3.0",
            "capabilities": {"streaming": True},
            "defaultInputModes": ["text"],
            "defaultOutputModes": ["text"],
            "skills": list(self.skills) + [
                {"id": f"tool-{t.name}", "name": t.name, "description": f"Bound tool {t.name} at {t.url}", "tags": ["tool"]}
                for t in self.rt.tools.values()
            ],
        }
        if self.rt.a2a_url:
            card["url"] = self.rt.a2a_url
        return card


class _Histories:
    def __init__(self) -> None:
        self._h: dict[str, list[dict]] = {}
        self._lock = threading.Lock()

    def turns(self, context_id: str) -> list[dict]:
        if not context_id:
            return []
        with self._lock:
            return list(self._h.get(context_id, []))

    def record(self, context_id: str, prompt: str, reply: str) -> None:
        if not context_id:
            return
        with self._lock:
            self._h.setdefault(context_id, []).extend(
                [{"role": "user", "content": prompt}, {"role": "assistant", "content": reply}]
            )


def _new_id() -> str:
    return str(uuid.uuid4())


def _jsonrpc_error(req_id, code: int, message: str) -> dict:
    return {"jsonrpc": "2.0", "id": req_id, "error": {"code": code, "message": message}}


def _stream_frames(response: dict) -> list[dict]:
    """ARC-9: task (submitted) → artifact-update (the reply) → final status-update (completed)."""
    req_id, result = response["id"], response["result"]
    task_id, context_id = _new_id(), result.get("contextId")
    events = [
        {"kind": "task", "id": task_id, "contextId": context_id, "status": {"state": "submitted"}},
        {"kind": "artifact-update", "taskId": task_id, "contextId": context_id, "lastChunk": True,
         "artifact": {"artifactId": _new_id(), "parts": result["parts"]}},
        {"kind": "status-update", "taskId": task_id, "contextId": context_id, "final": True,
         "status": {"state": "completed", "message": result}},
    ]
    return [{"jsonrpc": "2.0", "id": req_id, "result": ev} for ev in events]


def _prompt_of(params: Optional[dict]) -> tuple[str, str]:
    message = (params or {}).get("message") or {}
    parts = message.get("parts") or []
    prompt = "".join(p.get("text", "") for p in parts if isinstance(p, dict) and p.get("kind") == "text")
    return prompt, message.get("contextId") or ""


def make_handler(adapter: Adapter, histories: _Histories, log: Callable[[str], None]):
    class Handler(BaseHTTPRequestHandler):
        server_version = f"{adapter.name}/{adapter.version}"

        def _write_json(self, status: int, payload: dict) -> None:
            body = json.dumps(payload).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def _write_sse(self, frames: list[dict]) -> None:
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-cache")
            self.end_headers()
            for frame in frames:
                self.wfile.write(b"data: " + json.dumps(frame).encode() + b"\n\n")
                self.wfile.flush()

        def do_GET(self) -> None:  # noqa: N802
            path = self.path.split("?", 1)[0]
            if path in ("/healthz", "/readyz"):
                self.send_response(200)
                self.send_header("Content-Length", "2")
                self.end_headers()
                self.wfile.write(b"ok")
                return
            if path in ("/.well-known/agent-card.json", "/.well-known/agent.json"):
                self._write_json(200, adapter.card())
                return
            self.send_response(404)
            self.end_headers()

        def do_POST(self) -> None:  # noqa: N802
            length = int(self.headers.get("Content-Length", 0))
            raw = self.rfile.read(length) if length else b""
            try:
                req = json.loads(raw)
                if not isinstance(req, dict):
                    raise ValueError("request is not a JSON object")
            except (json.JSONDecodeError, ValueError) as e:
                self._write_json(200, _jsonrpc_error(None, -32700, f"parse error: {e}"))
                return
            req_id, method = req.get("id"), req.get("method")
            if method not in ("message/send", "message/stream"):
                self._write_json(200, _jsonrpc_error(req_id, -32601, f"method not found: {method}"))
                return
            prompt, context_id = _prompt_of(req.get("params"))
            session_id = self.headers.get(SESSION_HEADER, "")
            try:
                text = adapter.reply(prompt, histories.turns(context_id), session_id, context_id)
            except Exception as e:  # noqa: BLE001 - JSON-RPC error surface, not a crash
                log(f"reply failed: {e}\n{traceback.format_exc()}")
                self._write_json(200, _jsonrpc_error(req_id, -32000, f"agent failed: {e}"))
                return
            histories.record(context_id, prompt, text)
            result = {"kind": "message", "messageId": _new_id(), "role": "agent",
                      "parts": [{"kind": "text", "text": text}]}
            if context_id:
                result["contextId"] = context_id
            response = {"jsonrpc": "2.0", "id": req_id, "result": result}
            if method == "message/stream":
                self._write_sse(_stream_frames(response))
            else:
                self._write_json(200, response)

        def log_message(self, fmt, *args):  # noqa: A003 - stdlib override
            log(f"{self.address_string()} - {fmt % args}")

    return Handler


def serve(adapter_cls: type[Adapter], default_system_message: str = "") -> None:
    """Run the contract server for adapter_cls until the process is stopped."""
    rt = Runtime.from_env(default_system_message)
    adapter = adapter_cls(rt)

    def log(msg: str) -> None:
        print(f"{adapter.name}: {msg}", file=sys.stdout, flush=True)

    handler = make_handler(adapter, _Histories(), log)
    log(f'listening on :{PORT} (model {rt.model_name!r} at {rt.model_base_url!r}, {len(rt.tools)} tool(s))')
    ThreadingHTTPServer(("", PORT), handler).serve_forever()
