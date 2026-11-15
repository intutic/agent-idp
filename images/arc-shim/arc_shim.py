#!/usr/bin/env python3
"""arc-shim is the Agent Runtime Contract server every Agent-IDP catalog harness image is
built on (docs/spec/agent-runtime-contract.md; pkg/harness/contract.go is the Go ground truth).

A harness image is this file plus an adapter: a Python object with a `reply` method that turns
a prompt (and the conversation so far) into the agent's text, using whatever framework the
image is about — LangGraph, CrewAI, AutoGen, Google ADK, Microsoft Agent Framework, or a coding
agent driven through its CLI. Everything the contract asks for lives here, once:

  - GET /.well-known/agent-card.json (and /agent.json): the AgentCard, in the A2A v0.3 shape
    (`url` set to AGENTIDP_A2A_URL) and the v1.0 one (`supportedInterfaces`: JSON-RPC 1.0 and
    0.3 at that address), `capabilities.streaming: true` and the adapter's skills. Also the
    readiness probe, so it answers before the model is reachable. (ARC-1..4)
  - POST /: JSON-RPC 2.0, A2A v1.0 and v0.3 on one endpoint. A blocking send answers one
    message (message/send; SendMessage as {"message": ...}) (ARC-5, 6, 12). Every turn runs as a
    task: a stream (message/stream, SendStreamingMessage) follows it — the task, each step as it
    happens (answer text as artifact updates, the agent's other steps as working status updates
    numbered by metadata "agentidp.seq"), and a final status update (ARC-9, 12b) — and a send
    that asks not to wait (v0.3 configuration.blocking false, v1.0 returnImmediately) answers the
    task at once (ARC-14). tasks/get and GetTask, tasks/cancel and CancelTask (which stops the
    turn's subprocesses), tasks/resubscribe and SubscribeToTask answer for it (ARC-14..17); a
    finished task stays answerable, and survives a restart when a workspace is mounted. Push
    notification methods answer -32003: the platform's gateway delivers those. Unknown method →
    -32601, malformed request → -32700 (ARC-7, 8). The request's contextId is echoed on every
    result (ARC §3) and keys a per-contextId conversation history the adapter receives on every
    turn. AGENTIDP_TURN_TIMEOUT_SECONDS, when set, fails a turn that runs longer.
  - Environment: AGENTIDP_MODEL_BASE_URL, AGENTIDP_MODEL_NAME, AGENTIDP_SYSTEM_MESSAGE,
    AGENTIDP_A2A_URL, and TOOL_<NAME>_URL / _TOKEN / _PROTOCOL / _TOOLS for every bound tool
    (Runtime).
  - Tools: `bound_tools(rt)` discovers what every binding offers — an MCP server's tools/list
    (Streamable HTTP, JSON or SSE replies) or a UTCP manual's http tools — narrowed to the
    binding's TOOL_<NAME>_TOOLS, each with a `call` that presents the binding's token as
    "Authorization: Bearer <token>" (ARC §4b). A framework adapter wraps them as its own
    function tools; `openai_chat_with_tools` is the loop for an adapter that has none. With
    AGENTIDP_INTUTIC_GATE_URL set, Intutic's tool-call gate is asked before each call runs.
  - The inbound X-AgentIDP-Session header is handed to the adapter and, through
    `Runtime.model_headers`, forwarded on model calls so the guardian attributes usage to the
    session (M16/D17).

Standard library only: an adapter brings its own framework, the shim brings none.
"""

from __future__ import annotations

import base64
import http.client
import json
import os
import pathlib
import queue
import re
import shutil
import signal
import socket
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import traceback
import urllib.error
import urllib.parse
import urllib.request
import uuid
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, Callable, Iterator, Optional

PORT = int(os.environ.get("PORT", "8080"))
SESSION_HEADER = "X-AgentIDP-Session"
_TOOL_ENV = re.compile(r"^TOOL_([A-Z0-9_]+)_(URL|TOKEN|PROTOCOL|TOOLS)$")


@dataclass
class Tool:
    """One tool binding from TOOL_<NAME>_URL / _TOKEN / _PROTOCOL / _TOOLS (pkg/harness.BuildEnv):
    a server (MCP) or a manual (UTCP), and the tools of it the agent may use."""

    name: str
    url: str
    token: str = ""
    protocol: str = "mcp"
    allowed: list[str] = field(default_factory=list)
    # headers are sent on every call: a task's own MCP server's (add_task_tools).
    headers: dict = field(default_factory=dict)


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
            elif kind == "TOKEN":
                tool.token = value
            elif kind == "PROTOCOL":
                tool.protocol = value.lower()
            else:
                tool.allowed = [t.strip() for t in value.split(",") if t.strip()]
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


def state_key(session_id: str) -> str:
    """A short, file-name-safe key for a session's own state files in the workspace."""
    import hashlib
    return hashlib.sha256((session_id or "-").encode()).hexdigest()[:16]


_HOP_HEADERS = {"host", "connection", "keep-alive", "transfer-encoding", "te", "trailer", "upgrade", "proxy-connection"}
# The session model proxy's port: fixed, so the URL a CLI saves with its session (Hermes does)
# reaches the proxy again after the harness restarts. Inside the sandbox pod's own network; the
# guardian has 4000-4001, the exec daemon 9000, Code Mode 4444, the harness 8080 and 9090; an ACP
# conversation's own port (ACP_PRESTART's {port}) is from 20000-39999.
MODEL_PROXY_PORT_ENV = "ARC_MODEL_PROXY_PORT"
# The local MCP server's port, fixed for the same reason (a CLI's config names it): ARC_LOCAL_MCP_PORT, 4011.
LOCAL_MCP_PORT_ENV = "ARC_LOCAL_MCP_PORT"
_model_proxy: dict = {"port": None, "sessions": {}}
_model_proxy_lock = threading.Lock()


def session_model_url(rt: Runtime, session_id: str, key: str = "") -> str:
    """AGENTIDP_MODEL_BASE_URL behind a localhost proxy that adds the session header to every call
    (contract §5), for a CLI that cannot be told to send one: point the CLI at this URL instead.
    One proxy for the process, on ARC_MODEL_PROXY_PORT (default 4010), the session in the path
    (/s/<state_key>): the same URL for the session in every process, so a CLI that saved it with
    its session resumes it after a restart. Streamed answers pass through as they come. A call with
    no session goes through too, with no header added: an agent that only reaches its model on
    localhost (TrueForge refuses other private hosts) works either way. key names the URL instead
    of the session: for an agent whose model URL is set once (n8n's credential), re-registered for
    each turn's session; registering a key again moves it to that session."""
    if not rt.model_base_url:
        return rt.model_base_url
    upstream = urllib.parse.urlsplit(rt.model_base_url)
    key = key or state_key(session_id)
    with _model_proxy_lock:
        if _model_proxy["port"] is None:
            _model_proxy["port"] = _start_model_proxy(upstream)
        _model_proxy["sessions"][key] = rt.model_headers(session_id) if session_id else {}
        return f"http://127.0.0.1:{_model_proxy['port']}/s/{key}{upstream.path}"


def _start_model_proxy(upstream) -> int:
    want = int(os.environ.get(MODEL_PROXY_PORT_ENV, "4010") or 0)
    try:
        server = ThreadingHTTPServer(("127.0.0.1", want), _model_proxy_handler(upstream))
    except OSError as e:
        # Another harness on this host has the port (a local run, not a sandbox): a URL that
        # works until a restart, rather than none.
        print(f"arc-shim: the model proxy cannot listen on {want} ({e}); a CLI's saved model URL will not outlive a restart", flush=True)
        server = ThreadingHTTPServer(("127.0.0.1", 0), _model_proxy_handler(upstream))
    threading.Thread(target=server.serve_forever, daemon=True, name="model-proxy").start()
    return server.server_address[1]


def _model_proxy_handler(upstream):
    import http.client

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_):  # noqa: A003 - stdlib override
            pass

        def _forward(self) -> None:
            _, s, key, rest = (self.path.split("/", 3) + ["", "", "", ""])[:4]
            with _model_proxy_lock:
                extra = _model_proxy["sessions"].get(key) if s == "s" else None
            if extra is None:
                self.send_error(404, "not a session's model URL (http://127.0.0.1:<port>/s/<session>/...)")
                return
            length = int(self.headers.get("Content-Length", 0) or 0)
            body = self.rfile.read(length) if length else None
            headers = {k: v for k, v in self.headers.items() if k.lower() not in _HOP_HEADERS}
            headers.update(extra)
            conn, target = _model_connection(upstream._replace(path="/" + rest, query=""))
            try:
                conn.request(self.command, target, body=body, headers=headers)
                resp = conn.getresponse()
                self.send_response(resp.status, resp.reason)
                for k, v in resp.getheaders():
                    if k.lower() not in _HOP_HEADERS:
                        self.send_header(k, v)
                self.end_headers()
                while True:
                    chunk = resp.read1(65536) if hasattr(resp, "read1") else resp.read(65536)
                    if not chunk:
                        break
                    self.wfile.write(chunk)
                    self.wfile.flush()
            except OSError as e:
                try:
                    self.send_error(502, f"model endpoint unreachable: {e}")
                except OSError:
                    pass
            finally:
                conn.close()

        do_GET = do_POST = do_PUT = do_DELETE = _forward  # noqa: N815

    return Handler


HOLDS_PATH = "/agentidp/v1/holds"


def holds(rt: Runtime, session_id: str) -> list[dict]:
    """The session's model calls the platform's guardian holds for a person's approval (contract
    0.3, §3a): each {namespace, name, rule, reason, since, expiresAt}. Empty when there are none,
    and when the model endpoint is not a guardian."""
    if not session_id or not rt.model_base_url:
        return []
    u = urllib.parse.urlsplit(rt.model_base_url)
    url = f"{u.scheme}://{u.netloc}{HOLDS_PATH}?session={urllib.parse.quote(session_id)}"
    try:
        with urllib.request.urlopen(url, timeout=3) as resp:
            found = json.loads(resp.read()).get("holds") or []
    except (OSError, ValueError):
        return []
    return [h for h in found if isinstance(h, dict)]


def _timed_out(e: Exception) -> bool:
    return isinstance(e, TimeoutError) or (isinstance(e, urllib.error.URLError) and isinstance(e.reason, TimeoutError))


def _model_connection(u: urllib.parse.SplitResult, timeout: Optional[float] = None) -> tuple[http.client.HTTPConnection, str]:
    """A connection for the model URL u and the request target to send on it. A host NO_PROXY does
    not cover goes through HTTPS_PROXY / HTTP_PROXY, as every client in the sandbox does: a
    vendor's API reaches the vendor through the agent's egress gateway (a tunnel for TLS, the
    absolute URL for plain HTTP). The platform's own model endpoints are in NO_PROXY."""
    path = (u.path or "/") + (f"?{u.query}" if u.query else "")
    port = u.port or (443 if u.scheme == "https" else 80)
    proxy = None if urllib.request.proxy_bypass_environment(u.hostname or "") else urllib.request.getproxies_environment().get(u.scheme)
    if not proxy:
        cls = http.client.HTTPSConnection if u.scheme == "https" else http.client.HTTPConnection
        return cls(u.hostname, u.port, timeout=timeout), path
    p = urllib.parse.urlsplit(proxy if "://" in proxy else "http://" + proxy)
    if u.scheme == "https":
        conn = http.client.HTTPSConnection(p.hostname, p.port or 80, timeout=timeout)
        conn.set_tunnel(u.hostname, port)
        return conn, path
    return http.client.HTTPConnection(p.hostname, p.port or 80, timeout=timeout), f"http://{u.netloc}{path}"


def _post_model(url: str, body: bytes, headers: dict, timeout: Optional[float]) -> tuple[int, bytes]:
    """POSTs to the model and answers the status and body. The connection is the task's to
    close: a cancelled or timed-out turn closes it, and the call ends at once rather than when the
    model answers (a model call has no deadline of its own, contract 0.3 ARC-16)."""
    conn, path = _model_connection(urllib.parse.urlsplit(url), timeout)
    task = current_task()

    def close() -> None:
        sock = conn.sock
        if sock is not None:
            try:
                sock.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
        conn.close()

    remove = task.on_cancel(close) if task is not None else (lambda: None)
    try:
        conn.request("POST", path, body=body, headers=headers)
        resp = conn.getresponse()
        return resp.status, resp.read()
    except (OSError, http.client.HTTPException):
        if task is not None:
            task.check()
        raise
    finally:
        remove()
        conn.close()


def _chat_completion(rt: Runtime, body: dict, session_id: str, timeout: Optional[float]) -> dict:
    """One OpenAI-compatible chat completion; returns the first choice's message. It waits as long
    as the model takes (timeout None, the default for every caller): the turn's own timeout and its
    cancel are what end it. With a timeout, a call that times out while the guardian holds it for
    approval is made again: the guardian puts it back on the same approval. It is made once more
    when the hold is gone, as the approval may have landed between the timeout and the check."""
    if not rt.model_base_url:
        raise RuntimeError("AGENTIDP_MODEL_BASE_URL is not set")
    headers = {"Content-Type": "application/json", "Authorization": "Bearer " + rt.api_key}
    headers.update(rt.model_headers(session_id))
    data = json.dumps(body).encode()
    held = False
    while True:
        try:
            status, raw = _post_model(rt.model_base_url + "/chat/completions", data, headers, timeout)
        except (OSError, http.client.HTTPException) as e:
            if _timed_out(e):
                was_held, held = held, bool(holds(rt, session_id))
                if held or was_held:
                    continue
            raise RuntimeError(f"model endpoint unreachable: {e}") from e
        if status >= 400:
            raise RuntimeError(f"model endpoint returned {status}: {raw.decode(errors='replace')[:300]}")
        payload = json.loads(raw)
        break
    choices = payload.get("choices") or []
    if not choices:
        raise RuntimeError("model response had no choices")
    return choices[0]["message"]


def openai_chat(rt: Runtime, messages: list[dict], session_id: str = "", timeout: Optional[float] = None) -> str:
    """One OpenAI-compatible chat completion against the runtime's model, for adapters that
    need nothing more than the model (and as the fallback the framework adapters use when a
    framework cannot be pointed at a base URL)."""
    return _chat_completion(rt, {"model": rt.model_name, "messages": messages}, session_id, timeout).get("content") or ""


def openai_chat_with_tools(rt: Runtime, messages: list[dict], session_id: str = "", tools: Optional[list["BoundTool"]] = None,
                           max_rounds: int = 8, timeout: Optional[float] = None) -> str:
    """A chat completion that lets the model call tools: each round offers the tools as
    functions, runs the calls the model makes and hands it their results, until the model
    answers in text (or max_rounds is spent). The tools default to the turn's (turn_tools), each
    call a step of the turn."""
    tools = turn_tools(rt) if tools is None else tools
    by_name = {t.name: t for t in tools}
    messages = list(messages)
    for _ in range(max_rounds):
        body = {"model": rt.model_name, "messages": messages}
        if tools:
            body["tools"] = [{"type": "function", "function": {"name": t.name, "description": t.description, "parameters": t.parameters}}
                             for t in tools]
        message = _chat_completion(rt, body, session_id, timeout)
        calls = message.get("tool_calls") or []
        if not calls:
            return message.get("content") or ""
        messages.append({"role": "assistant", "content": message.get("content"), "tool_calls": calls})
        for call in calls:
            fn = call.get("function") or {}
            tool = by_name.get(fn.get("name", ""))
            if tool is None:
                result = f"error: no tool named {fn.get('name')!r}"
            else:
                try:
                    result = tool.call(json.loads(fn.get("arguments") or "{}"))
                except Exception as e:  # noqa: BLE001 - a failed tool call is the model's to see, not the turn's end
                    result = f"error: {e}"
            messages.append({"role": "tool", "tool_call_id": call.get("id", ""), "content": result})
    raise RuntimeError(f"the model was still calling tools after {max_rounds} rounds")


# ---- Tools ------------------------------------------------------------------------------

# MCP over Streamable HTTP. The client speaks 2026-07-28 only (stateless: version, client identity
# and capabilities in every request's _meta, mirrored into headers; no session); until 2026-10-23
# it fell back to the initialize handshake. The local server below still answers both eras: the
# coding-agent CLIs that connect to it choose their own revision (MCP_LEGACY_PROTOCOL_VERSION and
# _MCP_LEGACY_VERSIONS are for them).
MCP_PROTOCOL_VERSION = "2026-07-28"
MCP_LEGACY_PROTOCOL_VERSION = "2025-11-25"
_MCP_LEGACY_VERSIONS = ("2025-11-25", "2025-06-18", "2025-03-26")
_MCP_META_VERSION = "io.modelcontextprotocol/protocolVersion"


class HTTPStatusError(RuntimeError):
    """A non-2xx reply, its body kept for the error message."""

    def __init__(self, url: str, status: int, body: str):
        super().__init__(f"{url} returned {status}: {body[:200]}")
        self.status, self.body = status, body


def mcp_header_value(value: str) -> str:
    """An Mcp-* header value: as is when plain visible ASCII, else in the Base64 sentinel form."""
    plain = value != "" and value.strip() == value and not value.startswith("=?base64?") and all(0x20 <= ord(c) <= 0x7e for c in value)
    return value if plain else "=?base64?" + base64.b64encode(value.encode()).decode() + "?="


def _decode_header_value(value: str) -> str:
    if value.startswith("=?base64?") and value.endswith("?="):
        try:
            return base64.b64decode(value[len("=?base64?"):-2]).decode()
        except (ValueError, UnicodeDecodeError):
            return value
    return value


@dataclass
class BoundTool:
    """One tool the model may call: its name, description, JSON-schema parameters, and `call`,
    which runs it with the model's arguments and returns its result as text."""

    name: str
    description: str
    parameters: dict
    call: Callable[[dict], str]
    binding: str = ""


def _http_json(url: str, token: str = "", body: Optional[dict] = None, method: str = "POST", extra: Optional[dict] = None,
               timeout: float = 30.0) -> tuple[dict, dict]:
    """POST (or GET) JSON, accepting a JSON or a server-sent-events reply (MCP Streamable HTTP
    answers either). Returns the decoded object (the last SSE event's) and the response headers."""
    headers = {"Accept": "application/json, text/event-stream"}
    if body is not None:
        headers["Content-Type"] = "application/json"
    if token:
        headers["Authorization"] = "Bearer " + token
    headers.update(extra or {})
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode(errors="replace")
            resp_headers = {k.lower(): v for k, v in resp.headers.items()}
    except urllib.error.HTTPError as e:
        raise HTTPStatusError(url, e.code, e.read().decode(errors="replace")) from e
    except urllib.error.URLError as e:
        raise RuntimeError(f"{url} unreachable: {e.reason}") from e
    if not raw.strip():
        return {}, resp_headers
    if "text/event-stream" in resp_headers.get("content-type", ""):
        last = {}
        for line in raw.splitlines():
            if line.startswith("data:"):
                try:
                    last = json.loads(line[5:].strip())
                except ValueError:
                    continue
        return last, resp_headers
    return json.loads(raw), resp_headers


class _MCPClient:
    """A minimal MCP 2026-07-28 client over Streamable HTTP: tools/list and tools/call."""

    def __init__(self, binding: Tool):
        self.binding = binding
        self.next_id = 0
        self.lock = threading.Lock()

    def _id(self) -> int:
        with self.lock:
            self.next_id += 1
            return self.next_id

    def _rpc(self, method: str, params: dict) -> dict:
        params = dict(params, _meta={_MCP_META_VERSION: MCP_PROTOCOL_VERSION,
                                     "io.modelcontextprotocol/clientInfo": {"name": "arc-shim", "version": "0.2.0"},
                                     "io.modelcontextprotocol/clientCapabilities": {}})
        extra = {"MCP-Protocol-Version": MCP_PROTOCOL_VERSION, "Mcp-Method": method}
        if method == "tools/call":
            extra["Mcp-Name"] = mcp_header_value(params.get("name", ""))
        extra.update(self.binding.headers)
        reply, _ = _http_json(self.binding.url, self.binding.token,
                              {"jsonrpc": "2.0", "id": self._id(), "method": method, "params": params}, extra=extra)
        return self._result(method, reply)

    def _result(self, method: str, reply: dict) -> dict:
        if "error" in reply:
            raise RuntimeError(f"{self.binding.name}: {method}: {reply['error'].get('message', reply['error'])}")
        return reply.get("result") or {}

    def connect(self) -> list[dict]:
        return self._rpc("tools/list", {}).get("tools") or []

    def call(self, name: str, arguments: dict) -> str:
        result = self._rpc("tools/call", {"name": name, "arguments": arguments})
        text = "".join(c.get("text", "") for c in result.get("content") or [] if c.get("type") == "text")
        return ("error: " + text) if result.get("isError") else text


def _mcp_tools(binding: Tool) -> list[BoundTool]:
    client = _MCPClient(binding)
    out = []
    for spec in client.connect():
        name = spec.get("name", "")
        out.append(BoundTool(name=name, description=spec.get("description", ""),
                             parameters=spec.get("inputSchema") or {"type": "object", "properties": {}},
                             call=lambda args, n=name: client.call(n, args), binding=binding.name))
    return out


def _utcp_call(template: dict, token: str, arguments: dict) -> str:
    if template.get("call_template_type") != "http":
        raise RuntimeError(f"UTCP call template {template.get('call_template_type')!r} is not supported (http only)")
    extra = {}
    auth = template.get("auth") or {}
    if auth.get("auth_type") == "api_key" and auth.get("location", "header") == "header":
        extra[auth.get("var_name", "Authorization")] = str(auth.get("api_key", "")).replace("${TOKEN}", token)
    method = str(template.get("http_method", "POST")).upper()
    reply, _ = _http_json(template["url"], body=arguments if method != "GET" else None, method=method, extra=extra)
    if isinstance(reply, dict) and isinstance(reply.get("text"), str):
        return reply["text"]
    return json.dumps(reply)


def _utcp_tools(binding: Tool) -> list[BoundTool]:
    manual, _ = _http_json(binding.url, binding.token, method="GET")
    out = []
    for spec in manual.get("tools") or []:
        template = spec.get("tool_call_template") or {}
        out.append(BoundTool(name=spec.get("name", ""), description=spec.get("description", ""),
                             parameters=spec.get("inputs") or {"type": "object", "properties": {}},
                             call=lambda args, t=template: _utcp_call(t, binding.token, args), binding=binding.name))
    return out


def pydantic_args_model(tool: BoundTool):
    """A pydantic model of a tool's JSON-schema parameters, for frameworks that type tool
    arguments with pydantic (AutoGen, CrewAI). Imported lazily: the shim itself stays stdlib."""
    from typing import Any

    from pydantic import create_model

    kinds = {"string": str, "integer": int, "number": float, "boolean": bool, "array": list, "object": dict}
    required = set(tool.parameters.get("required") or [])
    fields = {}
    for name, spec in (tool.parameters.get("properties") or {}).items():
        kind = kinds.get((spec or {}).get("type"), Any)
        fields[name] = (kind, ...) if name in required else (Optional[kind], None)
    model_name = re.sub(r"\W", "_", tool.name).title().replace("_", "") + "Args"
    return create_model(model_name, **fields)


_local_mcp_lock = threading.Lock()
_local_mcp_url = ""


_tools_listed = threading.Condition()
_tools_listed_count = 0
_tools_generation = 0


def tools_generation() -> int:
    """How many times a task has added tools (add_task_tools): an agent process kept per
    conversation, which listed its tools when it started, is started again when this has moved on
    since, so a task's MCP servers reach it."""
    return _tools_generation


def local_mcp_listings() -> int:
    """How many tools/list calls the local MCP server has answered: read it before starting an
    agent, then wait_local_mcp_listed(that) to know the agent has its tools."""
    with _tools_listed:
        return _tools_listed_count


def wait_local_mcp_listed(after: int, timeout: float) -> bool:
    """Waits until the local MCP server answers a tools/list call beyond the after-th, or timeout
    passes: an agent that connects its MCP servers in the background (Qwen Code) offers its model
    no bound tool until then."""
    with _tools_listed:
        return _tools_listed.wait_for(lambda: _tools_listed_count > after, timeout)


def local_mcp_url(rt: Runtime, always: bool = False) -> str:
    """The URL of an MCP server on localhost that serves every tool the agent's bindings offer —
    MCP and UTCP alike, narrowed to TOOL_<NAME>_TOOLS, each call presenting its binding's token —
    for a harness whose framework speaks MCP but not UTCP, or cannot be told how to present a
    token (the coding-agent CLIs). "" when the agent has no tools, unless always (a CLI whose
    config file must name a server: it lists none until a task adds some). Started once, on
    127.0.0.1 only (nothing outside the sandbox pod reaches it), on ARC_LOCAL_MCP_PORT (4011), so
    its URL is the same after a restart."""
    global _local_mcp_url
    with _local_mcp_lock:
        if _local_mcp_url or not (rt.tools or always):
            return _local_mcp_url
        want = int(os.environ.get(LOCAL_MCP_PORT_ENV, "4011") or 0)
        try:
            server = ThreadingHTTPServer(("127.0.0.1", want), _local_mcp_handler(rt))
        except OSError as e:
            print(f"arc-shim: the local MCP server cannot listen on {want} ({e}); a CLI's saved MCP URL will not outlive a restart", flush=True)
            server = ThreadingHTTPServer(("127.0.0.1", 0), _local_mcp_handler(rt))
        threading.Thread(target=server.serve_forever, daemon=True).start()
        _local_mcp_url = f"http://127.0.0.1:{server.server_address[1]}/mcp"
        return _local_mcp_url


def _local_mcp_handler(rt: Runtime):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):  # noqa: D401 - quiet: the harness logs its own turns
            pass

        def do_GET(self):  # noqa: N802
            # Streamable HTTP: a client may open a server-to-client event stream with GET; a
            # server that offers none answers 405 (the MCP spec), which clients take as "no
            # stream" (a 501 made TrueForge's client log an error for every session).
            self.send_response(405)
            self.send_header("Allow", "POST")
            self.send_header("Content-Length", "0")
            self.end_headers()

        def do_DELETE(self):  # noqa: N802 - closing a session the server never issued
            self.do_GET()

        def do_POST(self):  # noqa: N802
            try:
                req = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
            except ValueError:
                return self._send({"jsonrpc": "2.0", "id": None, "error": {"code": -32700, "message": "parse error"}})
            method, rid = req.get("method", ""), req.get("id")
            params = req.get("params") or {}
            version = (params.get("_meta") or {}).get(_MCP_META_VERSION)
            modern = isinstance(version, str)
            if rid is None:  # a notification (notifications/initialized): no reply
                self.send_response(202)
                self.end_headers()
                return
            if modern:
                problem = self._modern_problem(method, params, version)
                if problem:
                    return self._send({"jsonrpc": "2.0", "id": rid, "error": problem[1]}, problem[0])
            tools = {t.name: t for t in bound_tools(rt)}
            if method == "initialize" and not modern:
                asked = params.get("protocolVersion")
                result = {"protocolVersion": asked if asked in _MCP_LEGACY_VERSIONS else MCP_LEGACY_PROTOCOL_VERSION,
                          "capabilities": {"tools": {}}, "serverInfo": {"name": "arc-shim-tools", "version": "0.2.0"}}
            elif method == "server/discover" and modern:
                result = {"supportedVersions": [MCP_PROTOCOL_VERSION, *_MCP_LEGACY_VERSIONS], "capabilities": {"tools": {}},
                          "_meta": {"io.modelcontextprotocol/serverInfo": {"name": "arc-shim-tools", "version": "0.2.0"}}}
            elif method == "tools/list":
                global _tools_listed_count
                with _tools_listed:
                    _tools_listed_count += 1
                    _tools_listed.notify_all()
                result = {"tools": [{"name": t.name, "description": t.description, "inputSchema": t.parameters} for t in tools.values()]}
            elif method == "tools/call":
                tool = tools.get(params.get("name", ""))
                if tool is None:
                    return self._send({"jsonrpc": "2.0", "id": rid, "error": {"code": -32602, "message": f"unknown tool {params.get('name')!r}"}})
                try:
                    text, is_error = tool.call(params.get("arguments") or {}), False
                except Exception as e:  # noqa: BLE001 - the calling agent sees the failure as the tool's result
                    text, is_error = str(e), True
                result = {"content": [{"type": "text", "text": text}], "isError": is_error}
            elif method == "ping" and not modern:
                result = {}
            else:
                return self._send({"jsonrpc": "2.0", "id": rid, "error": {"code": -32601, "message": f"method not found: {method}"}},
                                  404 if modern else 200)
            if modern:
                result["resultType"] = "complete"
                if method in ("server/discover", "tools/list"):
                    # The caching hints these results MUST carry. The list is this agent's bindings,
                    # re-read on every call: private to it, and never fresh past the call.
                    result["ttlMs"], result["cacheScope"] = 0, "private"
            self._send({"jsonrpc": "2.0", "id": rid, "result": result})

        def _modern_problem(self, method: str, params: dict, version: str):
            """The 2026-07-28 header and version checks: (status, error) or None."""
            if self.headers.get("MCP-Protocol-Version") != version:
                return 400, {"code": -32020, "message": "Header mismatch: MCP-Protocol-Version"}
            if version != MCP_PROTOCOL_VERSION:
                return 400, {"code": -32022, "message": "Unsupported protocol version",
                             "data": {"supported": [MCP_PROTOCOL_VERSION, *_MCP_LEGACY_VERSIONS], "requested": version}}
            if self.headers.get("Mcp-Method") != method:
                return 400, {"code": -32020, "message": "Header mismatch: Mcp-Method"}
            if method == "tools/call" and _decode_header_value(self.headers.get("Mcp-Name", "")) != params.get("name"):
                return 400, {"code": -32020, "message": "Header mismatch: Mcp-Name"}
            return None

        def _send(self, body: dict, status: int = 200):
            raw = json.dumps(body).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

    return Handler


# AGENTIDP_INTUTIC_GATE_URL, set when the agent's GuardrailPolicy turns on Intutic's tool-call gates
# (spec.intutic.toolGates), is the gates sidecar's check endpoint on localhost: every call to a
# platform tool is asked about first, and one the gate refuses or holds fails as the tool's error.
# Fail-closed: a gate that cannot answer refuses the call.
INTUTIC_GATE_URL_ENV = "AGENTIDP_INTUTIC_GATE_URL"
_no_proxy = urllib.request.build_opener(urllib.request.ProxyHandler({}))
_running_lock = threading.Lock()
_running_sessions: list[str] = []


def _gate_session() -> str:
    """The session a tool call belongs to: the calling thread's task's, else the one task running
    (a CLI calls the local MCP server from its own process), else none."""
    task = current_task()
    if task is not None:
        return task.session_id
    with _running_lock:
        return _running_sessions[0] if len(set(_running_sessions)) == 1 else ""


def intutic_gate(tool: str, args: dict) -> str:
    """Asks Intutic's gate whether a call to tool may run: "" when it may (or no gate is set, no
    AGENTIDP_INTUTIC_GATE_URL), else the gate's refusal."""
    url = os.environ.get(INTUTIC_GATE_URL_ENV, "")
    if not url:
        return ""
    body = json.dumps({"tool": tool, "input": args, "session": _gate_session()}).encode()
    try:
        req = urllib.request.Request(url, data=body, headers={"Content-Type": "application/json"}, method="POST")
        # The sidecar is on localhost: never through the egress proxy HTTP_PROXY names.
        with _no_proxy.open(req, timeout=30) as resp:
            answer = json.loads(resp.read() or b"{}")
    except Exception as e:  # noqa: BLE001 - fail-closed: no answer is no permission
        return f"[Intutic Governance] BLOCKED: the tool-call gate could not be reached ({e}); {tool} was not run"
    if answer.get("allowed"):
        return ""
    return answer.get("message") or f"[Intutic Governance] BLOCKED: {tool} was refused"


def _gated(tool: BoundTool) -> BoundTool:
    """tool, asking the gate first: a refused call answers as a tool's own error does ("error: "
    and the gate's reason), so the model reads why, and the turn goes on."""
    call = tool.call

    def gated(args: dict) -> str:
        refusal = intutic_gate(tool.name, args)
        if refusal:
            return "error: " + refusal
        return call(args)

    tool.call = gated
    return tool


# AGENTIDP_INTUTIC_HOOKS_HOME, set when the policy's tool-call gates cover a coding CLI's own tools,
# is the gates' home in the volume the sidecar shares: `intutic gates install` wrote the CLI's hook
# config there (~/.claude/settings.json, ~/.cursor/hooks.json, ...), naming hook scripts by their
# shared paths. link_intutic_hooks merges each file into the CLI's own home, after the shim has
# written what it writes there, and the shim does not start until it has: a CLI running without its
# hooks would run its tools ungated.
INTUTIC_HOOKS_HOME_ENV = "AGENTIDP_INTUTIC_HOOKS_HOME"


def _merge_config(dest: dict, src: dict) -> dict:
    """src's settings merged into dest's: objects key by key, lists extended by the entries they
    lack, and dest's own value kept where both set a scalar."""
    for key, value in src.items():
        mine = dest.get(key)
        if isinstance(mine, dict) and isinstance(value, dict):
            _merge_config(mine, value)
        elif isinstance(mine, list) and isinstance(value, list):
            mine.extend(v for v in value if v not in mine)
        elif key not in dest:
            dest[key] = value
    return dest


_YAML_KEY = re.compile(r"^([A-Za-z_][\w.-]*):")


def _yaml_blocks(text: str) -> dict[str, str]:
    """A YAML mapping's top-level entries, key by key, as their source lines."""
    blocks: dict[str, str] = {}
    key = ""
    for line in text.splitlines(keepends=True):
        m = _YAML_KEY.match(line)
        if m:
            key = m.group(1)
            blocks[key] = ""
        if key:
            blocks[key] += line
    return blocks


def _merge_yaml_blocks(dest: str, src: str, path: pathlib.Path) -> str:
    """src's top-level YAML entries added to dest's (the standard library has no YAML): each one
    dest lacks is appended, one it has as src has it is kept, and one it sets otherwise raises,
    since the CLI would read one or the other and the hooks may be the one lost."""
    have = _yaml_blocks(dest)
    out = dest if dest.endswith("\n") or not dest else dest + "\n"
    for key, block in _yaml_blocks(src).items():
        if key not in have:
            out += block if block.endswith("\n") else block + "\n"
        elif have[key].rstrip() != block.rstrip():
            raise RuntimeError(f"{path} sets {key}: already; Intutic's hooks would replace it: not merged")
    return out


def link_intutic_hooks(home: Optional[pathlib.Path] = None, remap: Optional[dict[str, pathlib.Path]] = None,
                       only: Optional[str] = None) -> list[str]:
    """Merges the gates' hook config into home (the CLI's HOME): each file under
    AGENTIDP_INTUTIC_HOOKS_HOME (the gates' own .intutic/ left where the hooks find it) at the same
    path, or under remap's directory for a leading directory remap names (Codex's ~/.codex is its
    CODEX_HOME, Pi's ~/.pi/agent its PI_CODING_AGENT_DIR), only the file only names when given. JSON and YAML files are merged into what the
    CLI's config already holds (a YAML file entry by top-level entry); any other file is copied.
    Answers the paths written; a no-op unless the gates cover the CLI's tools."""
    src_home = os.environ.get(INTUTIC_HOOKS_HOME_ENV, "")
    if not src_home:
        return []
    src_root, home = pathlib.Path(src_home), home or pathlib.Path.home()
    written = []
    for src in sorted(p for p in src_root.rglob("*") if p.is_file()):
        rel = src.relative_to(src_root)
        if rel.parts[0] == ".intutic" or (only and str(rel) != only):
            continue
        dest = home / rel
        for prefix, to in (remap or {}).items():
            n = len(pathlib.PurePath(prefix).parts)
            if rel.parts[:n] == pathlib.PurePath(prefix).parts:
                dest = to.joinpath(*rel.parts[n:])
                break
        dest.parent.mkdir(parents=True, exist_ok=True)
        if src.suffix == ".json" and dest.exists():
            merged = _merge_config(json.loads(dest.read_text() or "{}"), json.loads(src.read_text()))
            dest.write_text(json.dumps(merged, indent=2))
        elif src.suffix in (".yaml", ".yml") and dest.exists():
            dest.write_text(_merge_yaml_blocks(dest.read_text(), src.read_text(), dest))
        else:
            shutil.copyfile(src, dest)
            shutil.copymode(src, dest)
        written.append(str(dest))
    return written


# Set by a family whose CLI has a HOME other than the shim's (each conversation's own, as arc_acp
# gives with a config template, or one in the workspace): it links the hooks there itself.
HOOKS_LINKED_BY_FAMILY = False


def wait_intutic_hooks(timeout: float = 180.0) -> None:
    """Waits until the gates sidecar has written the hooks (its ready file, beside its home), and
    links them into HOME unless the family links them per conversation; raises when they are not
    written within timeout: fail-closed."""
    src_home = os.environ.get(INTUTIC_HOOKS_HOME_ENV, "")
    if not src_home:
        return
    ready = pathlib.Path(src_home).parent / "ready"
    deadline = time.monotonic() + timeout
    while not ready.exists():
        if time.monotonic() > deadline:
            raise RuntimeError(f"Intutic's gates wrote no hooks within {timeout:g}s ({ready}): the CLI is not started ungated")
        time.sleep(0.5)
    if HOOKS_LINKED_BY_FAMILY:
        print("arc-shim: Intutic's hook gates are written; the CLI's own HOME links them", flush=True)
        return
    written = link_intutic_hooks()
    print(f"arc-shim: Intutic's hook gates linked: {', '.join(written) or 'none'}", flush=True)


_tools_lock = threading.Lock()
_tools_cache: Optional[list[BoundTool]] = None


def bound_tools(rt: Runtime) -> list[BoundTool]:
    """Every tool the agent's bindings offer, narrowed to each binding's TOOL_<NAME>_TOOLS, named
    for the model (a tool's own name, prefixed with its binding only where two bindings offer
    the same one). Discovered once; a binding that cannot be reached is retried next turn."""
    global _tools_cache
    with _tools_lock:
        if _tools_cache is not None:
            return _tools_cache
        tools, complete = [], True
        for binding in rt.tools.values():
            if not binding.url:
                continue
            try:
                found = _utcp_tools(binding) if binding.protocol == "utcp" else _mcp_tools(binding)
            except Exception as e:  # noqa: BLE001 - one unreachable binding must not take the others down
                print(f"arc-shim: tool binding {binding.name}: {e}", file=sys.stderr, flush=True)
                complete = False
                continue
            tools += [t for t in found if not binding.allowed or t.name in binding.allowed]
        counts: dict[str, int] = {}
        for t in tools:
            counts[t.name] = counts.get(t.name, 0) + 1
        for t in tools:
            if counts[t.name] > 1:
                t.name = f"{t.binding}_{t.name}"
        tools = [_gated(t) for t in tools]
        if complete:
            _tools_cache = tools
        return tools


def turn_tools(rt: Runtime) -> list[BoundTool]:
    """bound_tools(rt) for this turn, each call recorded as the turn's steps (a tool-use, then its
    tool-result) when the turn runs as a task. For a framework adapter: it calls the tools on
    threads of its own, where current_task() sees no task, so the task is taken here, on the
    turn's thread. A tool call fails as the tool's own error would."""
    tools, task = bound_tools(rt), current_task()
    if task is None:
        return tools

    def stepped(tool: BoundTool) -> Callable[[dict], str]:
        def call(args: dict) -> str:
            task.emit(TaskEvent("tool-use", tool.name, {"tool": tool.name, "input": args}))
            try:
                out = tool.call(args)
            except Exception as e:
                task.emit(TaskEvent("tool-result", str(e)[:4000], {"tool": tool.name, "isError": True}))
                raise
            task.emit(TaskEvent("tool-result", out[:4000], {"tool": tool.name}))
            return out
        return call

    return [BoundTool(t.name, t.description, t.parameters, stepped(t), t.binding) for t in tools]


class Adapter:
    """What an image implements. Subclass and override `reply` (or `reply_stream`); set the class
    attributes for the card. `history` is the contextId's prior turns as {"role", "content"} dicts
    (user and agent alternating), never including the current prompt.

    `reply` returns the turn's whole answer. `reply_stream` yields the turn as it happens, as
    TaskEvents: "text" events are the answer (concatenated), the other kinds (thinking, tool-use,
    tool-result, status, log) are the steps a client watching the task sees along the way. Override
    one of the two; the default of each is built on the other's. A subprocess started with
    `run_cli` belongs to the turn's task, so cancelling the task (or its turn timeout) stops it.
    """

    name = "arc-shim"
    description = "An Agent Runtime Contract harness."
    version = "0.1.0"
    skills: list[dict] = []

    def __init__(self, rt: Runtime):
        self.rt = rt

    def reply(self, prompt: str, history: list[dict], session_id: str, context_id: str) -> str:
        if type(self).reply_stream is Adapter.reply_stream:
            raise NotImplementedError("an adapter overrides reply or reply_stream")
        return "".join(ev.text for ev in self.reply_stream(prompt, history, session_id, context_id) if ev.kind == "text")

    def reply_stream(self, prompt: str, history: list[dict], session_id: str, context_id: str) -> Iterator["TaskEvent"]:
        yield TaskEvent("text", self.reply(prompt, history, session_id, context_id))

    def card(self) -> dict:
        card = {
            "name": self.name,
            "description": self.description,
            "version": self.version,
            "protocolVersion": "0.3.0",
            "supportedInterfaces": [
                {"url": self.rt.a2a_url, "protocolBinding": "JSONRPC", "protocolVersion": "1.0"},
                {"url": self.rt.a2a_url, "protocolBinding": "JSONRPC", "protocolVersion": "0.3"},
            ],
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


class Transcript:
    """A conversation's turns, kept in a file in the workspace, for an agent whose own session does
    not survive what the conversation must (a restart, or each turn being a new run): append each
    turn, and hand the agent the conversation so far when it starts without it. One JSON line per
    turn, {"user": ..., "agent": ...}."""

    def __init__(self, path: pathlib.Path):
        self.path = path

    def append(self, prompt: str, reply: str) -> None:
        self.path.parent.mkdir(parents=True, exist_ok=True)
        torn = self.path.exists() and self.path.stat().st_size > 0 and not self.path.read_bytes().endswith(b"\n")
        with self.path.open("a", encoding="utf-8") as f:
            f.write(("\n" if torn else "") + json.dumps({"user": prompt, "agent": reply}) + "\n")

    def turns(self) -> list[dict]:
        if not self.path.exists():
            return []
        out = []
        for line in self.path.read_text(encoding="utf-8").splitlines():
            try:
                turn = json.loads(line)
            except ValueError:
                continue  # a line cut short by a stop mid-write
            if isinstance(turn, dict):
                out.append(turn)
        return out

    def preface(self, prompt: str) -> str:
        """prompt, after the conversation so far when there is any."""
        return preface(prompt, [(t.get("user", ""), t.get("agent", "")) for t in self.turns()])


def preface(prompt: str, turns: list[tuple[str, str]]) -> str:
    """prompt, after the conversation so far (turns: (user, agent) pairs) when there is any: for
    an agent that takes one task text, not a conversation."""
    lines = [f"User: {user}\nYou: {agent}" for user, agent in turns]
    return ("The conversation so far:\n" + "\n".join(lines) + "\n\nNow:\n" + prompt) if lines else prompt


def history_turns(history: list[dict]) -> list[tuple[str, str]]:
    """An Adapter's history ({"role", "content"}, user and agent alternating) as (user, agent) pairs."""
    users = [h["content"] for h in history if h.get("role") == "user"]
    agents = [h["content"] for h in history if h.get("role") != "user"]
    return list(zip(users, agents))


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


# ---------------------------------------------------------------------------------------------
# Tasks (ARC-14..17). A blocking send without a task answers one message, as before; a stream,
# or a send that asks not to wait (v0.3 configuration.blocking=false, v1.0 returnImmediately),
# runs the turn as a task: it has an id, runs on a worker thread, records every step with a
# sequence number, and can be fetched, cancelled and resubscribed to until the shim forgets it.

EVENT_KINDS = ("text", "thinking", "tool-use", "tool-result", "status", "log")
_STATES = ("submitted", "working", "input-required", "completed", "canceled", "failed")
_TERMINAL = frozenset({"completed", "canceled", "failed"})
_V1_STATE = {s: "TASK_STATE_" + s.upper().replace("-", "_") for s in _STATES}
TURN_TIMEOUT_ENV = "AGENTIDP_TURN_TIMEOUT_SECONDS"
_KEEP_TASKS = 1000


@dataclass
class TaskEvent:
    """One step of a turn. kind is one of EVENT_KINDS; "text" is answer text (appended to the
    reply), the others are what the agent did on the way. data is the step's structured detail
    (a tool's name and input, say)."""
    kind: str
    text: str = ""
    data: dict = field(default_factory=dict)

    def __post_init__(self) -> None:
        if self.kind not in EVENT_KINDS:
            raise ValueError(f"event kind {self.kind!r} is not one of {EVENT_KINDS}")


class Canceled(Exception):
    """The turn's task was cancelled, or ran past its turn timeout."""


def _now() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


class Task:
    """One turn run as a task. Everything about it is guarded by its condition variable, which
    every change notifies so a stream can follow it."""

    def __init__(self, task_id: str, context_id: str, session_id: str, prompt: str, message_id: str,
                 timeout: float = 0.0) -> None:
        self.id, self.context_id, self.session_id, self.prompt = task_id, context_id, session_id, prompt
        self.message_id = message_id
        self.state = "submitted"
        self.output: list[str] = []
        self.events: list[dict] = []
        self.error = ""
        self.created = self.updated = _now()
        self.deadline = time.monotonic() + timeout if timeout > 0 else None
        self.timeout = timeout
        self.cancel_requested = False
        self.timed_out = False
        self.approvals: list[dict] = []
        self.env: dict = {}  # the turn's own environment variables (agentidp.task "env")
        self.brief: dict = {}  # what the send's agentidp.task data part carried
        self._asking: Optional[dict] = None  # what the turn asks its caller (ask), while it waits
        self._answer: Optional[list[dict]] = None
        self.on_change: Optional[Callable[["Task"], None]] = None
        self._cond = threading.Condition()
        self._procs: set[subprocess.Popen] = set()
        self._cancel_hooks: list[Callable[[], None]] = []

    # -- the turn's side -----------------------------------------------------------------------

    def set_approvals(self, pending: list[dict]) -> None:
        """Records the model calls the guardian holds for the task: while any is pending the task
        waits for input (an approver's verdict), and works again once none is."""
        with self._cond:
            self.approvals = list(pending)
            if self.state in _TERMINAL:
                return
            waiting = "input-required" if self.approvals or self._asking is not None else "working"
            if self.state != waiting and self.state != "submitted":
                self.state = waiting
                self._changed()

    def ask(self, question: dict, timeout: Optional[float] = None) -> Optional[list[dict]]:
        """Stops the turn for its caller's input: the task is input-required, with question as
        its status metadata ("agentidp.input"), until the caller sends a message on the task;
        answers that message's parts (None when the task ended or timeout passed first). How a
        harness whose own agent asks for something (TrueForge's tool approvals) asks the task's
        caller."""
        with self._cond:
            if self.state in _TERMINAL:
                return None
            self._asking, self._answer = dict(question), None
            self.state = "input-required"
            self._changed()
            self._cond.wait_for(lambda: self._answer is not None or self.state in _TERMINAL, timeout)
            answer, self._asking, self._answer = self._answer, None, None
            if self.state not in _TERMINAL:
                self.state = "input-required" if self.approvals else "working"
                self._changed()
            return answer

    def answer(self, parts: list[dict]) -> bool:
        """Hands a caller's message to the turn that asks for it; False when none asks."""
        with self._cond:
            if self._asking is None or self.state in _TERMINAL:
                return False
            self._answer = list(parts)
            self._cond.notify_all()
            return True

    def emit(self, ev: TaskEvent) -> None:
        with self._cond:
            if self.state in _TERMINAL:
                return
            self.state = "input-required" if self.approvals or self._asking is not None else "working"
            self.events.append({"seq": len(self.events) + 1, "kind": ev.kind, "text": ev.text,
                                "data": ev.data, "ts": _now()})
            if ev.kind == "text" and ev.text:
                self.output.append(ev.text)
            self._changed()

    def start(self) -> None:
        with self._cond:
            if self.state == "submitted":
                self.state = "working"
                self._changed()

    def finish(self, state: str, error: str = "") -> bool:
        """Moves the task to a terminal state; False when it already was in one."""
        with self._cond:
            if self.state in _TERMINAL:
                return False
            self.state, self.error = state, error
            self._changed()
            return True

    def check(self) -> None:
        """Raises Canceled when the task was cancelled or ran out of time."""
        if self.timed_out or (self.deadline is not None and time.monotonic() > self.deadline):
            self.timed_out = True
            raise Canceled(f"the turn ran past its {self.timeout:g}s timeout ({TURN_TIMEOUT_ENV})")
        if self.cancel_requested:
            raise Canceled("the task was canceled")

    def register(self, proc: subprocess.Popen) -> None:
        with self._cond:
            self._procs.add(proc)
        if self.cancel_requested:
            _stop_process(proc)

    def unregister(self, proc: subprocess.Popen) -> None:
        with self._cond:
            self._procs.discard(proc)

    def on_cancel(self, hook: Callable[[], None]) -> Callable[[], None]:
        """Runs hook when the task is cancelled (or times out): how an adapter whose agent
        outlives one turn (a CLI kept running as a server) interrupts the turn without stopping
        the agent. Returns a function that unregisters it. A hook added after the cancel runs
        at once."""
        with self._cond:
            if not self.cancel_requested:
                self._cancel_hooks.append(hook)

                def remove() -> None:
                    with self._cond:
                        if hook in self._cancel_hooks:
                            self._cancel_hooks.remove(hook)
                return remove
        hook()
        return lambda: None

    # -- the client's side ---------------------------------------------------------------------

    def cancel(self, timed_out: bool = False) -> bool:
        """Ends the task now (canceled, or failed when its turn timed out) and stops its
        subprocesses; False when the task had already ended. A turn that cannot be interrupted (a
        framework's model call in flight) runs on, but nothing it reports afterwards is kept."""
        with self._cond:
            if self.state in _TERMINAL:
                return False
            self.cancel_requested = True
            self.timed_out = self.timed_out or timed_out
            procs, hooks = list(self._procs), list(self._cancel_hooks)
        for proc in procs:
            _stop_process(proc)
        for hook in hooks:
            try:
                hook()
            except Exception:  # noqa: BLE001 - a failing hook must not keep the task running
                pass
        if timed_out:
            self.finish("failed", f"the turn ran past its {self.timeout:g}s timeout ({TURN_TIMEOUT_ENV})")
        else:
            self.finish("canceled", "the task was canceled")
        return True

    def wait(self, after_seq: int, after_state: str, timeout: float) -> None:
        """Blocks until an event after after_seq is recorded, the state leaves after_state, or
        timeout passes."""
        with self._cond:
            self._cond.wait_for(lambda: len(self.events) > after_seq or self.state != after_state, timeout)

    def snapshot(self) -> dict:
        with self._cond:
            return {"id": self.id, "contextId": self.context_id, "state": self.state, "prompt": self.prompt,
                    "messageId": self.message_id, "output": "".join(self.output), "events": list(self.events),
                    "error": self.error, "created": self.created, "updated": self.updated,
                    "approvals": list(self.approvals), "asking": dict(self._asking) if self._asking else None}

    def _changed(self) -> None:
        self.updated = _now()
        self._cond.notify_all()
        if self.on_change is not None:
            self.on_change(self)

    # -- persistence ---------------------------------------------------------------------------

    @classmethod
    def restore(cls, doc: dict) -> "Task":
        t = cls(doc["id"], doc.get("contextId", ""), "", doc.get("prompt", ""), doc.get("messageId", ""))
        t.state, t.error = doc.get("state", "failed"), doc.get("error", "")
        t.events = list(doc.get("events", []))
        t.output = [e["text"] for e in t.events if e.get("kind") == "text" and e.get("text")]
        t.created, t.updated = doc.get("created", t.created), doc.get("updated", t.updated)
        if t.state not in _TERMINAL:
            # The process that ran it is gone, and with it the work; say so rather than leave a
            # task that never ends.
            t.state, t.error = "failed", "the harness restarted while this task was running"
        return t


_spawn_requests: "queue.Queue[tuple]" = queue.Queue()
_spawner_lock = threading.Lock()
_spawner_started = False


def popen_lasting(args, **kwargs) -> subprocess.Popen:
    """subprocess.Popen(args, **kwargs) from a thread of the shim's that lives as long as it does,
    for a process meant to outlive the turn that starts it: a CLI kept per conversation, a server
    beside it. A child may ask the kernel to signal it when its parent dies (PR_SET_PDEATHSIG: Grok
    Build does), and the kernel's parent is the thread that forked it, so one started from a task's
    worker thread is killed when that turn ends."""
    global _spawner_started
    with _spawner_lock:
        if not _spawner_started:
            threading.Thread(target=_spawner, daemon=True, name="spawner").start()
            _spawner_started = True
    done: dict = {}
    ready = threading.Event()
    _spawn_requests.put((args, kwargs, done, ready))
    ready.wait()
    if "error" in done:
        raise done["error"]
    return done["proc"]


def _spawner() -> None:
    while True:
        args, kwargs, done, ready = _spawn_requests.get()
        try:
            done["proc"] = subprocess.Popen(args, **kwargs)
        except BaseException as e:  # noqa: BLE001 - raised in the caller's thread
            done["error"] = e
        ready.set()


def _stop_process(proc: subprocess.Popen) -> None:
    """SIGTERM to the process's group, SIGKILL after five seconds."""
    try:
        os.killpg(proc.pid, signal.SIGTERM)
    except (ProcessLookupError, PermissionError):
        return

    def reap() -> None:
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except (ProcessLookupError, PermissionError):
                pass

    threading.Thread(target=reap, daemon=True).start()


class _TaskStore:
    """Tasks by id. With a workspace mounted (AGENTIDP_WORKSPACE), each task is also a JSON file
    under <workspace>/.arc/tasks, so a task and its steps outlive the process: a hibernated
    session resumes with its finished tasks still answerable. Bounded: past _KEEP_TASKS the
    oldest finished tasks are forgotten, files included."""

    def __init__(self, directory: Optional[pathlib.Path]) -> None:
        self._tasks: dict[str, Task] = {}
        self._lock = threading.Lock()
        self._dir = directory
        if directory is not None:
            try:
                directory.mkdir(parents=True, exist_ok=True)
            except OSError as e:
                # A workspace the harness cannot write (a volume owned by another user) costs the
                # tasks their durability, never the harness.
                print(f"arc-shim: tasks kept in memory only: {directory} is not writable ({e})", file=sys.stderr, flush=True)
                self._dir = directory = None
        if directory is not None:
            for f in sorted(directory.glob("*.json"), key=lambda f: f.stat().st_mtime):
                try:
                    task = Task.restore(json.loads(f.read_text()))
                except (OSError, ValueError, KeyError):
                    continue
                self._tasks[task.id] = task
                self._save(task)

    def add(self, task: Task) -> None:
        task.on_change = self._save
        with self._lock:
            self._tasks[task.id] = task
            self._evict()
        self._save(task)

    def get(self, task_id: str) -> Optional[Task]:
        with self._lock:
            return self._tasks.get(task_id)

    def _evict(self) -> None:
        if len(self._tasks) <= _KEEP_TASKS:
            return
        for task_id in [t.id for t in self._tasks.values() if t.state in _TERMINAL][: len(self._tasks) - _KEEP_TASKS]:
            self._tasks.pop(task_id, None)
            if self._dir is not None:
                (self._dir / f"{task_id}.json").unlink(missing_ok=True)

    def _save(self, task: Task) -> None:
        if self._dir is None:
            return
        path = self._dir / f"{task.id}.json"
        tmp = path.with_suffix(".tmp")
        try:
            tmp.write_text(json.dumps(task.snapshot()))
            os.replace(tmp, path)
        except OSError:
            pass  # a full or read-only workspace costs durability, never the turn


_current = threading.local()


def current_task() -> Optional[Task]:
    """The task the calling thread's turn runs as, or None on a blocking send."""
    return getattr(_current, "task", None)


def run_cli(args: list[str], cwd=None, env: Optional[dict] = None, on_line: Optional[Callable[[str], None]] = None,
            stdin: Optional[str] = None) -> subprocess.CompletedProcess:
    """Runs a CLI for the current turn: in its own process group, so cancelling the turn's task
    (or its turn timeout) stops it and everything it started; stdout is handed to on_line line by
    line as it is printed, and returned whole with stderr. Raises Canceled when stopped."""
    task = current_task()
    if task is not None and task.env:
        env = dict(env if env is not None else os.environ, **task.env)
    proc = subprocess.Popen(args, cwd=cwd, env=env, stdin=subprocess.PIPE if stdin is not None else subprocess.DEVNULL,
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, start_new_session=True)
    if task is not None:
        task.register(proc)
    stderr: list[str] = []
    reader = threading.Thread(target=lambda: stderr.append(proc.stderr.read()), daemon=True)
    reader.start()
    if stdin is not None:
        try:
            proc.stdin.write(stdin)
            proc.stdin.close()
        except BrokenPipeError:
            pass
    out: list[str] = []
    try:
        for line in proc.stdout:
            out.append(line)
            if on_line is not None:
                on_line(line.rstrip("\n"))
        proc.wait()
    finally:
        if task is not None:
            task.unregister(proc)
        reader.join(timeout=5)
    if task is not None:
        task.check()
    return subprocess.CompletedProcess(args, proc.returncode, "".join(out), "".join(stderr))


def _turn_timeout() -> float:
    try:
        return max(0.0, float(os.environ.get(TURN_TIMEOUT_ENV, "0") or 0))
    except ValueError:
        return 0.0


# UNBOUNDED_CALL_SECONDS is what "no deadline" is for a client that needs a number: a week, past
# any turn a sandbox lives to finish.
UNBOUNDED_CALL_SECONDS = 7 * 24 * 3600.0


def model_timeout() -> float:
    """The read timeout to give a framework's model client that takes only a number: the turn's
    own timeout when the platform sets one, else UNBOUNDED_CALL_SECONDS. A model SDK's default
    (openai's and litellm's ten minutes) would end, and retry, a call the contract lets run
    (0.3, ARC-16); the turn's timeout and its cancel are what end a turn."""
    return _turn_timeout() or UNBOUNDED_CALL_SECONDS


_HOLD_POLL = 2.0


def _watch_holds(rt: Runtime, task: Task) -> None:
    """While task runs, reports the model calls the guardian holds for its session: a status step
    when one starts waiting for a person's approval and when it stops, and the pending ones in
    the task's metadata ("agentidp.approvals"). While one is pending the task is input-required,
    its status naming the ApprovalRequest ("agentidp.approval"): an approver decides it
    (DecideApproval, or a message on the task carrying {"agentidp.approval": {"namespace",
    "name", "verdict"}}, which the platform's gateway records as the caller's decision), and the
    held call, and the task, go on."""
    pending: dict[tuple, dict] = {}
    while task.state not in _TERMINAL:
        now = {(h.get("namespace"), h.get("name")): h for h in holds(rt, task.session_id)}
        for key, h in now.items():
            if key not in pending:
                task.emit(TaskEvent("status", f"waiting for approval {key[0]}/{key[1]}: {h.get('reason', '')}",
                                    {"agentidp.approval": dict(h, phase="Pending")}))
        for key, h in pending.items():
            if key not in now:
                task.emit(TaskEvent("status", f"approval {key[0]}/{key[1]} resolved", {"agentidp.approval": dict(h, phase="Resolved")}))
        if now.keys() != pending.keys():
            task.set_approvals(list(now.values()))
        pending = now
        with task._cond:
            task._cond.wait_for(lambda: task.state in _TERMINAL, _HOLD_POLL)


TASK_KEY = "agentidp.task"


def turn_env(base: Optional[dict] = None) -> dict:
    """The environment for a process the current turn starts: base (default os.environ) with the
    turn's own variables (a send's agentidp.task "env"). A process that outlives the turn (a CLI
    kept per conversation) keeps those of the turn that started it."""
    env = dict(base if base is not None else os.environ)
    task = current_task()
    if task is not None:
        env.update(task.env)
    return env


class Conversations:
    """The agent processes an adapter keeps, one per conversation (contextId and session): made on
    a conversation's first turn, made again when its process has exited or a task has added tools
    since it started (tools_generation: the agent listed its tools when it started), and closed once
    idle for idle seconds with no turn running. Each resumes its session from the workspace when
    made again. With max_live, at most that many are kept: a new one closes the least recently used
    with no turn running first (an agent whose conversations each run a server, OpenClaw's gateway
    of a gigabyte and more, would otherwise fill the sandbox's memory). make(context_id, session_id)
    answers an object with alive, close(), last_used (a time.monotonic()) and turn_lock."""

    def __init__(self, make: Callable[[str, str], Any], idle: float, name: str, max_live: int = 0):
        self._make, self._idle, self._max_live = make, idle, max_live
        self._items: dict[str, tuple[Any, int]] = {}
        self._lock = threading.Lock()
        threading.Thread(target=self._reap, daemon=True, name=f"{name}-reaper").start()

    def get(self, context_id: str, session_id: str):
        key = f"{context_id or 'stateless'}\x00{session_id}"
        with self._lock:
            conv, generation = self._items.pop(key, (None, -1))
            if conv is not None:
                if conv.alive and (generation == tools_generation() or conv.turn_lock.locked()):
                    self._items[key] = (conv, generation)
                    return conv
                # Before its successor resumes the same session; one half exited (the agent, or a
                # server it runs beside it) leaves the other running until closed.
                conv.close()
            if self._max_live:
                idle = sorted((c.last_used, k) for k, (c, _) in self._items.items() if not c.turn_lock.locked())
                for _, k in idle[:max(0, len(self._items) - self._max_live + 1)]:
                    self._items.pop(k)[0].close()
            generation = tools_generation()
            conv = self._make(context_id, session_id)
            self._items[key] = (conv, generation)
            return conv

    def _reap(self) -> None:
        while True:
            time.sleep(60)
            now = time.monotonic()
            with self._lock:
                idle = [k for k, (c, _) in self._items.items()
                        if now - c.last_used > self._idle and not c.turn_lock.locked()]
                closing = [self._items.pop(k)[0] for k in idle]
            for conv in closing:
                conv.close()


_task_tools_lock = threading.Lock()


def add_task_tools(rt: Runtime, tools: list[dict]) -> list[str]:
    """Adds a task's MCP servers ({"name", "url", "headers"}) to the agent's tools, as bindings
    named task_<name>: what bound_tools and the local MCP server offer from then on, in this
    sandbox (one conversation's, for a session-scoped agent). Answers the names it added."""
    global _tools_cache, _tools_generation
    added = []
    with _task_tools_lock:
        for t in tools:
            name = "task_" + re.sub(r"[^a-z0-9_]", "_", str(t.get("name", "")).lower()).strip("_")
            url = str(t.get("url", ""))
            if name == "task_" or not url.startswith(("http://", "https://")):
                continue
            headers = {str(k): str(v) for k, v in (t.get("headers") or {}).items()}
            old = rt.tools.get(name)
            if old is not None and old.url == url and old.headers == headers:
                continue
            rt.tools[name] = Tool(name=name, url=url, headers=headers)
            added.append(name)
        if added:
            with _tools_lock:
                _tools_cache = None
            _tools_generation += 1
    return added


def _write_task_files(files: list[dict]) -> int:
    """Writes a send's files under the workspace, by their relative paths; answers how many."""
    root = os.environ.get("AGENTIDP_WORKSPACE")
    if not root:
        return 0
    base = os.path.realpath(root)
    n = 0
    for f in files:
        rel = str(f.get("path", ""))
        target = os.path.realpath(os.path.join(base, rel))
        if not rel or os.path.isabs(rel) or not target.startswith(base + os.sep):
            continue
        os.makedirs(os.path.dirname(target), exist_ok=True)
        with open(target, "w", encoding="utf-8") as out:
            out.write(str(f.get("content", "")))
        n += 1
    return n


def _clone_task_repos(repos: list[dict], emit: Callable[["TaskEvent"], None]) -> None:
    """Clones a send's repositories under the workspace's repos/ (once each, shallow), through the
    platform's egress proxy (HTTPS_PROXY): a repository it cannot reach is said, not fatal."""
    root = os.environ.get("AGENTIDP_WORKSPACE")
    if not root or not repos:
        return
    if shutil.which("git") is None:
        emit(TaskEvent("status", "the workspace's repositories are not cloned: this harness has no git"))
        return
    for r in repos:
        url = str(r.get("url", ""))
        name = re.sub(r"\.git$", "", url.rstrip("/").rsplit("/", 1)[-1])
        if not url.startswith("https://") or not re.fullmatch(r"[A-Za-z0-9._-]+", name or ""):
            continue
        dest = os.path.join(root, "repos", name)
        if os.path.isdir(dest):
            continue
        try:
            run_cli(["git", "clone", "--depth", "1", url, dest])
            emit(TaskEvent("status", f"cloned {url} into repos/{name}"))
        except Canceled:
            raise
        except Exception as e:  # noqa: BLE001 - a repository out of reach does not fail the turn
            emit(TaskEvent("status", f"could not clone {url}: {e}"))


def _prepare_task(rt: Runtime, task: Task) -> None:
    """Applies what the send's agentidp.task data part carries before the turn: its files and
    repositories in the workspace, its environment, its MCP servers among the tools."""
    brief = task.brief
    if not brief:
        return
    task.env = {str(k): str(v) for k, v in (brief.get("env") or {}).items()}
    if brief.get("files"):
        n = _write_task_files(brief["files"])
        if n:
            task.emit(TaskEvent("status", f"wrote {n} file(s) into the workspace"))
    if brief.get("tools"):
        added = add_task_tools(rt, brief["tools"])
        if added:
            task.emit(TaskEvent("status", "tools: " + ", ".join(added)))
    _clone_task_repos(brief.get("repos") or [], task.emit)


def _run_task(adapter: Adapter, histories: _Histories, task: Task, log: Callable[[str], None]) -> None:
    """The worker thread of one task: the adapter's turn, its events recorded, its end set. The
    turn timeout stops the task's subprocesses when it passes; a turn with none still ends failed
    the moment it next reports, and its late answer is discarded."""
    _current.task = task
    with _running_lock:
        _running_sessions.append(task.session_id)
    if task.session_id and adapter.rt.model_base_url:
        threading.Thread(target=_watch_holds, args=(adapter.rt, task), daemon=True, name=f"holds-{task.id}").start()
    timer = None
    if task.deadline is not None:
        timer = threading.Timer(max(0.0, task.deadline - time.monotonic()), task.cancel, kwargs={"timed_out": True})
        timer.daemon = True
        timer.start()
    try:
        task.start()
        _prepare_task(adapter.rt, task)
        history = histories.turns(task.context_id)
        for ev in adapter.reply_stream(task.prompt, history, task.session_id, task.context_id):
            task.check()
            task.emit(ev)
        task.check()
        if task.finish("completed"):
            histories.record(task.context_id, task.prompt, "".join(task.output))
    except Exception as e:  # noqa: BLE001 - the task's failure, not a crash
        if task.timed_out:
            task.finish("failed", f"the turn ran past its {task.timeout:g}s timeout ({TURN_TIMEOUT_ENV})")
        elif task.cancel_requested:
            task.finish("canceled", "the task was canceled")
        else:
            log(f"task {task.id} failed: {e}\n{traceback.format_exc()}")
            task.finish("failed", f"agent failed: {e}")
    finally:
        if timer is not None:
            timer.cancel()
        with _running_lock:
            _running_sessions.remove(task.session_id)
        _current.task = None


# -- wire shapes ------------------------------------------------------------------------------


def _new_id() -> str:
    return str(uuid.uuid4())


def _jsonrpc_error(req_id, code: int, message: str) -> dict:
    return {"jsonrpc": "2.0", "id": req_id, "error": {"code": code, "message": message}}


def _text_part(text: str, v1: bool) -> dict:
    return {"text": text} if v1 else {"kind": "text", "text": text}


def _data_part(data: dict, v1: bool) -> dict:
    return {"data": data} if v1 else {"kind": "data", "data": data}


def _agent_message(snap: dict, parts: list[dict], v1: bool, metadata: Optional[dict] = None) -> dict:
    msg = {"messageId": _new_id(), "role": "ROLE_AGENT" if v1 else "agent", "parts": parts,
           "taskId": snap["id"], "contextId": snap["contextId"]}
    if not v1:
        msg["kind"] = "message"
    if metadata:
        msg["metadata"] = metadata
    return msg


def _event_message(snap: dict, ev: dict, v1: bool) -> dict:
    """A non-text step as the agent message a status update carries: the step as a data part,
    its text (if any) as a text part, and its kind and sequence number in the metadata."""
    parts = [_data_part({"agentidp.event": {"kind": ev["kind"], "text": ev["text"], "data": ev["data"]}}, v1)]
    if ev["text"]:
        parts.insert(0, _text_part(ev["text"], v1))
    return _agent_message(snap, parts, v1, {"agentidp.event": ev["kind"], "agentidp.seq": ev["seq"]})


def _final_message(snap: dict, v1: bool) -> Optional[dict]:
    if snap["state"] == "completed":
        return _agent_message(snap, [_text_part(snap["output"], v1)], v1)
    if snap["state"] == "input-required":
        if snap.get("asking"):
            q = snap["asking"]
            return _agent_message(snap, [_text_part(q.get("text", "the turn waits for your input"), v1)], v1, {"agentidp.input": q})
        if snap.get("approvals"):
            h = snap["approvals"][0]
            text = f"waiting for approval {h.get('namespace')}/{h.get('name')}: {h.get('reason', '')}"
            return _agent_message(snap, [_text_part(text, v1)], v1, {"agentidp.approval": h})
    if snap["error"]:
        return _agent_message(snap, [_text_part(snap["error"], v1)], v1)
    return None


def _status(snap: dict, v1: bool, message: Optional[dict]) -> dict:
    status = {"state": _V1_STATE[snap["state"]] if v1 else snap["state"], "timestamp": snap["updated"]}
    if message is not None:
        status["message"] = message
    return status


def _task_doc(snap: dict, v1: bool, history_length: Optional[int] = None) -> dict:
    """The task as GetTask/tasks/get answers it: its status, its answer so far as one artifact,
    and its history: the user's message, then every step as an agent message (so a client that
    resubscribes, or polls, sees what happened before it looked)."""
    user = {"messageId": snap["messageId"] or _new_id(), "role": "ROLE_USER" if v1 else "user",
            "parts": [_text_part(snap["prompt"], v1)], "taskId": snap["id"], "contextId": snap["contextId"]}
    if not v1:
        user["kind"] = "message"
    history = [user] + [_event_message(snap, ev, v1) for ev in snap["events"] if ev["kind"] != "text"]
    if history_length is not None and history_length >= 0:
        history = history[len(history) - history_length:] if history_length else []
    doc = {"id": snap["id"], "contextId": snap["contextId"], "status": _status(snap, v1, _final_message(snap, v1)),
           "history": history, "metadata": {"agentidp.seq": len(snap["events"])}}
    if snap.get("approvals") and snap["state"] not in _TERMINAL:
        doc["metadata"]["agentidp.approvals"] = snap["approvals"]
    if snap["output"]:
        doc["artifacts"] = [{"artifactId": f"{snap['id']}-reply", "name": "reply", "parts": [_text_part(snap["output"], v1)]}]
    if not v1:
        doc["kind"] = "task"
    return doc


def _event_frame(snap: dict, ev: dict, first_text: bool, v1: bool) -> dict:
    meta = {"agentidp.seq": ev["seq"], "agentidp.event": ev["kind"]}
    if ev["kind"] == "text":
        update = {"taskId": snap["id"], "contextId": snap["contextId"], "append": not first_text, "lastChunk": False,
                  "artifact": {"artifactId": f"{snap['id']}-reply", "name": "reply", "parts": [_text_part(ev["text"], v1)]},
                  "metadata": meta}
        return {"artifactUpdate": update} if v1 else {"kind": "artifact-update", **update}
    working = dict(snap, state="working")
    update = {"taskId": snap["id"], "contextId": snap["contextId"], "final": False,
              "status": _status(working, v1, _event_message(snap, ev, v1)), "metadata": meta}
    if v1:
        update.pop("final")
    return {"statusUpdate": update} if v1 else {"kind": "status-update", **update}


def _status_frame(snap: dict, v1: bool, final: Optional[bool] = None) -> dict:
    """The task's state as a status update: final when it ended or stopped for input, unless
    final says otherwise (a resubscribe that follows a task through its wait)."""
    if final is None:
        final = snap["state"] in _TERMINAL or snap["state"] == "input-required"
    shown = final or snap["state"] == "input-required"
    update = {"taskId": snap["id"], "contextId": snap["contextId"],
              "status": _status(snap, v1, _final_message(snap, v1) if shown else None),
              "metadata": {"agentidp.seq": len(snap["events"])}}
    if not v1:
        update["final"] = final
        return {"kind": "status-update", **update}
    return {"statusUpdate": update}


# ---------------------------------------------------------------------------------------------
# JSON-RPC

_SEND_V03, _SEND_V10 = ("message/send", "message/stream"), ("SendMessage", "SendStreamingMessage")
_STREAMING = ("message/stream", "SendStreamingMessage")
_GET, _CANCEL, _SUBSCRIBE = ("tasks/get", "GetTask"), ("tasks/cancel", "CancelTask"), ("tasks/resubscribe", "SubscribeToTask")
_PUSH = ("tasks/pushNotificationConfig/set", "tasks/pushNotificationConfig/get", "tasks/pushNotificationConfig/list",
         "tasks/pushNotificationConfig/delete", "CreateTaskPushNotificationConfig", "GetTaskPushNotificationConfig",
         "ListTaskPushNotificationConfigs", "DeleteTaskPushNotificationConfig")
_TASK_NOT_FOUND, _TASK_NOT_CANCELABLE, _PUSH_NOT_SUPPORTED = -32001, -32002, -32003
_KEEPALIVE = 15.0


def _prompt_of(params: Optional[dict]) -> tuple[str, str]:
    """The text of a message's text parts (v0.3: kind "text"; v1.0: a part with "text" and no
    kind), and its contextId."""
    message = (params or {}).get("message") or {}
    parts = message.get("parts") or []
    prompt = "".join(p.get("text", "") for p in parts
                     if isinstance(p, dict) and isinstance(p.get("text"), str) and p.get("kind", "text") == "text")
    return prompt, message.get("contextId") or ""


def _task_brief(message: dict) -> dict:
    """A message's agentidp.task data part (v0.3 {"kind": "data", "data": ...}; v1.0 {"data":
    {"data": ...}})."""
    for p in message.get("parts") or []:
        if not isinstance(p, dict):
            continue
        data = p.get("data")
        if isinstance(data, dict) and "kind" not in p and isinstance(data.get("data"), dict):
            data = data["data"]
        if isinstance(data, dict) and isinstance(data.get(TASK_KEY), dict):
            return data[TASK_KEY]
    return {}


def _returns_immediately(params: Optional[dict]) -> bool:
    config = (params or {}).get("configuration") or {}
    return config.get("blocking") is False or config.get("returnImmediately") is True


def _history_length(params: Optional[dict]) -> Optional[int]:
    value = (params or {}).get("historyLength")
    return value if isinstance(value, int) else None


def make_handler(adapter: Adapter, histories: _Histories, log: Callable[[str], None], store: Optional[_TaskStore] = None):
    store = store if store is not None else _TaskStore(None)
    timeout = _turn_timeout()

    def run(task: Task) -> None:
        threading.Thread(target=_run_task, args=(adapter, histories, task, log), daemon=True, name=f"task-{task.id}").start()

    def new_task(params: Optional[dict], prompt: str, context_id: str, session_id: str, start: bool = True) -> Task:
        message = (params or {}).get("message") or {}
        task = Task(_new_id(), context_id, session_id, prompt, message.get("messageId") or "", timeout)
        task.brief = _task_brief(message)
        store.add(task)
        if start:
            run(task)
        return task

    class Handler(BaseHTTPRequestHandler):
        server_version = f"{adapter.name}/{adapter.version}"

        def _write_json(self, status: int, payload: dict) -> None:
            body = json.dumps(payload).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def _start_sse(self) -> None:
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-cache")
            self.end_headers()

        def _send_frame(self, req_id, result: dict) -> None:
            self.wfile.write(b"data: " + json.dumps({"jsonrpc": "2.0", "id": req_id, "result": result}).encode() + b"\n\n")
            self.wfile.flush()

        def _follow(self, req_id, task: Task, v1: bool, history_length: Optional[int] = None,
                    begin: Optional[Callable[[], None]] = None, through_input: bool = False) -> None:
            """Streams task: its snapshot first, then each step and state change as it happens,
            until the task ends or stops for input (through_input, a resubscribe's, follows it
            through the wait to its end). begin starts a new task's turn once the snapshot is out,
            so the stream sees every step. A client that goes away stops the stream, never the
            task."""
            snap = task.snapshot()
            try:
                self._start_sse()
                first = _task_doc(snap, v1, history_length)
                self._send_frame(req_id, {"task": first} if v1 else first)
            except (BrokenPipeError, ConnectionResetError):
                return
            finally:
                if begin is not None:
                    begin()
            try:
                seq, state = len(snap["events"]), snap["state"]
                text_sent = any(e["kind"] == "text" for e in snap["events"])
                waited = False
                while True:
                    if state in _TERMINAL or (state == "input-required" and not through_input):
                        self._send_frame(req_id, _status_frame(snap, v1))
                        return
                    if state == "input-required" and not waited:
                        self._send_frame(req_id, _status_frame(dict(snap), v1, final=False))
                    waited = state == "input-required"
                    task.wait(seq, state, _KEEPALIVE)
                    snap = task.snapshot()
                    if len(snap["events"]) == seq and snap["state"] == state:
                        self.wfile.write(b": keepalive\n\n")  # an SSE comment: holds idle proxies open
                        self.wfile.flush()
                        continue
                    for ev in snap["events"][seq:]:
                        self._send_frame(req_id, _event_frame(snap, ev, not text_sent and ev["kind"] == "text", v1))
                        text_sent = text_sent or ev["kind"] == "text"
                    seq = len(snap["events"])
                    if snap["state"] != state and snap["state"] not in _TERMINAL and snap["state"] != "input-required":
                        self._send_frame(req_id, _status_frame(snap, v1))
                    if snap["state"] != state:
                        waited = False
                    state = snap["state"]
            except (BrokenPipeError, ConnectionResetError):
                return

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
            self.send_header("Content-Length", "0")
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
            req_id, method, params = req.get("id"), req.get("method"), req.get("params")
            v1 = isinstance(method, str) and "/" not in method
            if method in _GET + _CANCEL + _SUBSCRIBE:
                self._task_call(req_id, method, params, v1)
                return
            if method in _PUSH:
                self._write_json(200, _jsonrpc_error(req_id, _PUSH_NOT_SUPPORTED,
                                                     "push notifications are not supported by the harness: the platform's gateway delivers them"))
                return
            if method not in _SEND_V03 + _SEND_V10:
                self._write_json(200, _jsonrpc_error(req_id, -32601, f"method not found: {method}"))
                return
            prompt, context_id = _prompt_of(params)
            session_id = self.headers.get(SESSION_HEADER, "")
            referenced = ((params or {}).get("message") or {}).get("taskId")
            if referenced:
                # Continuing a task is for one whose turn asks its caller (Task.ask); a message
                # naming any other is a mistake the client should hear about.
                task = store.get(referenced)
                if task is None:
                    self._write_json(200, _jsonrpc_error(req_id, _TASK_NOT_FOUND, f"task not found: {referenced}"))
                    return
                if not task.answer(((params or {}).get("message") or {}).get("parts") or []):
                    self._write_json(200, _jsonrpc_error(req_id, -32602,
                                                         f"task {referenced} is {task.state} and asks for nothing; send a new message without a taskId"))
                    return
                if method in _STREAMING:
                    self._follow(req_id, task, v1, through_input=True)
                    return
                doc = _task_doc(task.snapshot(), v1)
                self._write_json(200, {"jsonrpc": "2.0", "id": req_id, "result": {"task": doc} if v1 else doc})
                return
            if method in _STREAMING:
                task = new_task(params, prompt, context_id, session_id, start=False)
                self._follow(req_id, task, v1, begin=lambda: run(task))
                return
            if _returns_immediately(params):
                doc = _task_doc(new_task(params, prompt, context_id, session_id).snapshot(), v1, _history_length((params or {}).get("configuration")))
                self._write_json(200, {"jsonrpc": "2.0", "id": req_id, "result": {"task": doc} if v1 else doc})
                return
            # A blocking send runs as a task too, so run_cli, cancel and the turn timeout work
            # the same way; it answers the one message it always has.
            task = new_task(params, prompt, context_id, session_id)
            snap = task.snapshot()
            while snap["state"] not in _TERMINAL and snap["state"] != "input-required":
                task.wait(len(snap["events"]), snap["state"], _KEEPALIVE)
                snap = task.snapshot()
            if snap["state"] == "input-required":
                # Stopped for input (an approval): answered with the task, as A2A's blocking send
                # answers an interrupted one; the client follows it from here.
                doc = _task_doc(snap, v1)
                self._write_json(200, {"jsonrpc": "2.0", "id": req_id, "result": {"task": doc} if v1 else doc})
                return
            if snap["state"] != "completed":
                self._write_json(200, _jsonrpc_error(req_id, -32000, snap["error"] or f"the task ended {snap['state']}"))
                return
            text = snap["output"]
            message = {"messageId": _new_id(), "role": "ROLE_AGENT" if v1 else "agent", "parts": [_text_part(text, v1)]}
            if not v1:
                message["kind"] = "message"
            if context_id:
                message["contextId"] = context_id
            self._write_json(200, {"jsonrpc": "2.0", "id": req_id, "result": {"message": message} if v1 else message})

        def _task_call(self, req_id, method: str, params: Optional[dict], v1: bool) -> None:
            task_id = (params or {}).get("id") or ""
            task = store.get(task_id) if task_id else None
            if task is None:
                self._write_json(200, _jsonrpc_error(req_id, _TASK_NOT_FOUND, f"task not found: {task_id}"))
                return
            if method in _SUBSCRIBE:
                self._follow(req_id, task, v1, through_input=True)
                return
            if method in _CANCEL and not task.cancel():
                self._write_json(200, _jsonrpc_error(req_id, _TASK_NOT_CANCELABLE, f"task {task_id} is {task.state} and cannot be canceled"))
                return
            doc = _task_doc(task.snapshot(), v1, _history_length(params))
            self._write_json(200, {"jsonrpc": "2.0", "id": req_id, "result": doc})

        def log_message(self, fmt, *args):  # noqa: A003 - stdlib override
            log(f"{self.address_string()} - {fmt % args}")

    return Handler


def _task_dir() -> Optional[pathlib.Path]:
    workspace = os.environ.get("AGENTIDP_WORKSPACE", "")
    if not workspace or not os.path.isdir(workspace):
        return None
    return pathlib.Path(workspace) / ".arc" / "tasks"


# A vendor-hosted model (ManagedAgent model.backend Vendor): the agent's egress gateway terminates
# the vendor's TLS with a CA of the agent's own, mounted at AGENTIDP_EGRESS_CA. The harness, and
# every CLI it starts, trusts it beside the system's roots: a bundle of both for what replaces its
# roots with a file, the CA alone for Node, which adds it to its own.
EGRESS_CA_ENV = "AGENTIDP_EGRESS_CA"
EGRESS_CA_VARS = ("SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO", "NODE_EXTRA_CA_CERTS")
_SYSTEM_ROOTS = ("/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/cert.pem")


def trust_egress_ca(directory: Optional[str] = None) -> Optional[str]:
    """Builds the trust bundle for AGENTIDP_EGRESS_CA, when set, and points this process's
    environment at it (children inherit it). Returns the bundle's path, or None."""
    ca = os.environ.get(EGRESS_CA_ENV, "")
    if not ca or not os.path.isfile(ca):
        return None
    bundle = os.path.join(directory or tempfile.gettempdir(), "agentidp-egress-ca-bundle.pem")
    if os.environ.get("SSL_CERT_FILE") != bundle:
        system = _system_roots()
        parts = [pathlib.Path(system).read_text()] if system else []
        parts.append(pathlib.Path(ca).read_text())
        tmp = bundle + ".tmp"
        with open(tmp, "w") as f:
            f.write("\n".join(parts))
        os.replace(tmp, bundle)
    for name in EGRESS_CA_VARS:
        os.environ[name] = bundle
    os.environ["NODE_EXTRA_CA_CERTS"] = ca
    return bundle


def _system_roots() -> str:
    """The system's root bundle: what SSL_CERT_FILE names already, else OpenSSL's, else the
    usual distribution paths. "" when there is none."""
    paths = ssl.get_default_verify_paths()
    for path in (os.environ.get("SSL_CERT_FILE", ""), paths.cafile or "", paths.openssl_cafile or "", *_SYSTEM_ROOTS):
        if path and os.path.isfile(path):
            return path
    return ""


def serve(adapter_cls: type[Adapter], default_system_message: str = "") -> None:
    """Run the contract server for adapter_cls until the process is stopped."""
    trust_egress_ca()
    wait_intutic_hooks()
    rt = Runtime.from_env(default_system_message)
    adapter = adapter_cls(rt)

    def log(msg: str) -> None:
        print(f"{adapter.name}: {msg}", file=sys.stdout, flush=True)

    handler = make_handler(adapter, _Histories(), log, _TaskStore(_task_dir()))
    log(f'listening on :{PORT} (model {rt.model_name!r} at {rt.model_base_url!r}, {len(rt.tools)} tool(s))')
    ThreadingHTTPServer(("", PORT), handler).serve_forever()
