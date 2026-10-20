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
  - POST /: JSON-RPC 2.0, A2A v1.0 and v0.3 on one endpoint. SendMessage answers
    {"message": ...} and SendStreamingMessage streams that one message (ARC-12); message/send
    answers one `message` result, and message/stream a task, an artifact-update and a final
    status-update, each a JSON-RPC response echoing the request id (ARC-5, 6, 9). The task
    methods of both versions answer "task not found" (-32001): the shim replies with messages
    and keeps no tasks. Unknown method → -32601, malformed request → -32700 (ARC-7, 8). The
    request's contextId is echoed on every result (ARC §3) and keys a per-contextId
    conversation history the adapter receives on every turn.
  - Environment: AGENTIDP_MODEL_BASE_URL, AGENTIDP_MODEL_NAME, AGENTIDP_SYSTEM_MESSAGE,
    AGENTIDP_A2A_URL, and TOOL_<NAME>_URL / _TOKEN / _PROTOCOL / _TOOLS for every bound tool
    (Runtime).
  - Tools: `bound_tools(rt)` discovers what every binding offers — an MCP server's tools/list
    (Streamable HTTP, JSON or SSE replies) or a UTCP manual's http tools — narrowed to the
    binding's TOOL_<NAME>_TOOLS, each with a `call` that presents the binding's token as
    "Authorization: Bearer <token>" (ARC §4b). A framework adapter wraps them as its own
    function tools; `openai_chat_with_tools` is the loop for an adapter that has none.
  - The inbound X-AgentIDP-Session header is handed to the adapter and, through
    `Runtime.model_headers`, forwarded on model calls so the guardian attributes usage to the
    session (M16/D17).

Standard library only: an adapter brings its own framework, the shim brings none.
"""

from __future__ import annotations

import base64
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


def _chat_completion(rt: Runtime, body: dict, session_id: str, timeout: float) -> dict:
    """One OpenAI-compatible chat completion; returns the first choice's message."""
    if not rt.model_base_url:
        raise RuntimeError("AGENTIDP_MODEL_BASE_URL is not set")
    headers = {"Content-Type": "application/json", "Authorization": "Bearer " + rt.api_key}
    headers.update(rt.model_headers(session_id))
    req = urllib.request.Request(rt.model_base_url + "/chat/completions", data=json.dumps(body).encode(), headers=headers, method="POST")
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
    return choices[0]["message"]


def openai_chat(rt: Runtime, messages: list[dict], session_id: str = "", timeout: float = 120.0) -> str:
    """One OpenAI-compatible chat completion against the runtime's model, for adapters that
    need nothing more than the model (and as the fallback the framework adapters use when a
    framework cannot be pointed at a base URL)."""
    return _chat_completion(rt, {"model": rt.model_name, "messages": messages}, session_id, timeout).get("content") or ""


def openai_chat_with_tools(rt: Runtime, messages: list[dict], session_id: str = "", tools: Optional[list["BoundTool"]] = None,
                           max_rounds: int = 8, timeout: float = 120.0) -> str:
    """A chat completion that lets the model call tools: each round offers the tools as
    functions, runs the calls the model makes and hands it their results, until the model
    answers in text (or max_rounds is spent)."""
    tools = bound_tools(rt) if tools is None else tools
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

# MCP over Streamable HTTP in both eras: 2026-07-28 first (stateless: version, client identity and
# capabilities in every request's _meta, mirrored into headers; no session), and the initialize
# handshake (MCP_LEGACY_PROTOCOL_VERSION) for a server that refuses a modern request without a
# modern protocol error. The local server below answers both.
MCP_PROTOCOL_VERSION = "2026-07-28"
MCP_LEGACY_PROTOCOL_VERSION = "2025-11-25"
_MCP_LEGACY_VERSIONS = ("2025-11-25", "2025-06-18", "2025-03-26")
_MCP_META_VERSION = "io.modelcontextprotocol/protocolVersion"
# JSON-RPC codes only a 2026-07-28 server answers a modern request with.
_MCP_MODERN_ERRORS = {-32020, -32022, -32601}


class HTTPStatusError(RuntimeError):
    """A non-2xx reply, kept whole so the MCP client can tell a modern server's protocol error
    from a legacy server's refusal of a modern request."""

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
    """A minimal dual-era MCP client over Streamable HTTP: tools/list and tools/call, in the
    server's era (see MCP_PROTOCOL_VERSION), which it learns on the first request."""

    def __init__(self, binding: Tool):
        self.binding = binding
        self.legacy = False
        self.session = ""
        self.next_id = 0
        self.lock = threading.Lock()

    def _id(self) -> int:
        with self.lock:
            self.next_id += 1
            return self.next_id

    def _rpc(self, method: str, params: Optional[dict] = None) -> dict:
        if not self.legacy:
            try:
                return self._modern(method, params or {})
            except HTTPStatusError as e:
                if not 400 <= e.status < 500 or _is_modern_error(e.body):
                    raise
            self._initialize()
        return self._legacy(method, params)

    def _modern(self, method: str, params: dict) -> dict:
        params = dict(params, _meta={_MCP_META_VERSION: MCP_PROTOCOL_VERSION,
                                     "io.modelcontextprotocol/clientInfo": {"name": "arc-shim", "version": "0.2.0"},
                                     "io.modelcontextprotocol/clientCapabilities": {}})
        extra = {"MCP-Protocol-Version": MCP_PROTOCOL_VERSION, "Mcp-Method": method}
        if method == "tools/call":
            extra["Mcp-Name"] = mcp_header_value(params.get("name", ""))
        reply, _ = _http_json(self.binding.url, self.binding.token,
                              {"jsonrpc": "2.0", "id": self._id(), "method": method, "params": params}, extra=extra)
        return self._result(method, reply)

    def _initialize(self):
        self._legacy("initialize", {"protocolVersion": MCP_LEGACY_PROTOCOL_VERSION, "capabilities": {},
                                    "clientInfo": {"name": "arc-shim", "version": "0.2.0"}})
        self._legacy("notifications/initialized", notify=True)
        self.legacy = True

    def _legacy(self, method: str, params: Optional[dict] = None, notify: bool = False) -> dict:
        payload = {"jsonrpc": "2.0", "method": method}
        if params is not None:
            payload["params"] = params
        if not notify:
            payload["id"] = self._id()
        extra = {"MCP-Protocol-Version": MCP_LEGACY_PROTOCOL_VERSION}
        with self.lock:
            if self.session:
                extra["Mcp-Session-Id"] = self.session
        reply, headers = _http_json(self.binding.url, self.binding.token, payload, extra=extra)
        if headers.get("mcp-session-id"):
            self.session = headers["mcp-session-id"]
        return {} if notify else self._result(method, reply)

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


def _is_modern_error(body: str) -> bool:
    try:
        return (json.loads(body).get("error") or {}).get("code") in _MCP_MODERN_ERRORS
    except (ValueError, AttributeError):
        return False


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


def local_mcp_url(rt: Runtime) -> str:
    """The URL of an MCP server on localhost that serves every tool the agent's bindings offer —
    MCP and UTCP alike, narrowed to TOOL_<NAME>_TOOLS, each call presenting its binding's token —
    for a harness whose framework speaks MCP but not UTCP, or cannot be told how to present a
    token (the coding-agent CLIs). "" when the agent has no tools. Started once, on 127.0.0.1
    only: nothing outside the sandbox pod reaches it."""
    global _local_mcp_url
    with _local_mcp_lock:
        if _local_mcp_url or not rt.tools:
            return _local_mcp_url
        server = ThreadingHTTPServer(("127.0.0.1", 0), _local_mcp_handler(rt))
        threading.Thread(target=server.serve_forever, daemon=True).start()
        _local_mcp_url = f"http://127.0.0.1:{server.server_address[1]}/mcp"
        return _local_mcp_url


def _local_mcp_handler(rt: Runtime):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):  # noqa: D401 - quiet: the harness logs its own turns
            pass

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
        if complete:
            _tools_cache = tools
        return tools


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


# The A2A methods the shim answers, by protocol version, and the task methods it answers
# "task not found" to.
_SEND_V03, _SEND_V10 = ("message/send", "message/stream"), ("SendMessage", "SendStreamingMessage")
_TASK_METHODS = ("tasks/get", "tasks/cancel", "tasks/resubscribe", "GetTask", "CancelTask", "SubscribeToTask")
_TASK_NOT_FOUND = -32001


def _prompt_of(params: Optional[dict]) -> tuple[str, str]:
    """The text of a message's text parts (v0.3: kind "text"; v1.0: a part with "text" and no
    kind), and its contextId."""
    message = (params or {}).get("message") or {}
    parts = message.get("parts") or []
    prompt = "".join(p.get("text", "") for p in parts
                     if isinstance(p, dict) and isinstance(p.get("text"), str) and p.get("kind", "text") == "text")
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
            if method in _TASK_METHODS:
                self._write_json(200, _jsonrpc_error(req_id, _TASK_NOT_FOUND, "task not found: this agent answers with messages and keeps no tasks"))
                return
            if method not in _SEND_V03 + _SEND_V10:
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
            if method in _SEND_V10:
                message = {"messageId": _new_id(), "role": "ROLE_AGENT", "parts": [{"text": text}]}
                if context_id:
                    message["contextId"] = context_id
                response = {"jsonrpc": "2.0", "id": req_id, "result": {"message": message}}
                if method == "SendStreamingMessage":
                    self._write_sse([response])
                else:
                    self._write_json(200, response)
                return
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
