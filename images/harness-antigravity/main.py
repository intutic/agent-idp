#!/usr/bin/env python3
"""harness-antigravity: Google's Antigravity CLI (`antigravity`, `agy`) on arc-shim, on the
platform's model.

Antigravity runs on a Gemini API key (settings.json modelProvider "gemini", GEMINI_API_KEY, the
platform's placeholder: the guardian holds the real one) against GOOGLE_GEMINI_BASE_URL, which
names a localhost proxy of the adapter's: the CLI asks for its own model ids (gemini-3.1-pro-preview,
a flash-lite one for its helper calls), and the proxy puts the agent's model in their place on
the way to the platform's Gemini route, behind the shim's session model proxy (the session header
on every call). It also drops the comments of an event stream, which the CLI's parser refuses: the
keep-alive the guardian sends on a call it holds for approval. And it moves the tool responses the
CLI sends in a model content to a user content, where the router's Gemini translation reads them.

One process per conversation, in headless streaming mode (--input-format and --output-format
stream-json): a turn is one {"event": "user"} line on its stdin, its step_update events the turn's
steps (text deltas, tool calls and their output) until the turn's result. A cancel interrupts it
with SIGINT (an INTERRUPTED result). Each conversation's id (its init event's) is kept in the
workspace, and a new process resumes it (--conversation). Tools need no approval
(--dangerously-skip-permissions): the platform's sandbox contains what the agent does. The agent's
tools are the shim's localhost MCP server, in mcp_config.json; the agent's system message opens a
conversation's first prompt (Antigravity documents no instructions file).
"""

from __future__ import annotations

import json
import os
import pathlib
import queue
import re
import signal
import subprocess
import threading
import time
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Iterator

import arc_shim

WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
HOME = WORKSPACE / ".arc" / "antigravity" / "home"
# The CLI's HOME is in the workspace: settings() links the hooks there (arc_shim.wait_intutic_hooks).
arc_shim.HOOKS_LINKED_BY_FAMILY = True
IDLE_SECONDS = 1800.0
SERVER = "agentidp"
_OUTPUT_LIMIT = 4000
_MODEL_PATH = re.compile(r"^(/v1beta/models/)[^/:]+(:)")
_HOP = {"host", "connection", "keep-alive", "transfer-encoding", "te", "trailer", "upgrade", "proxy-connection", "content-length"}


def _clip(text) -> str:
    text = text if isinstance(text, str) else json.dumps(text)
    return text if len(text) <= _OUTPUT_LIMIT else text[:_OUTPUT_LIMIT] + "…"


def model_path(path: str, model: str) -> str:
    """A Gemini API path with model in place of the one the CLI asked for."""
    return _MODEL_PATH.sub(lambda m: m.group(1) + model + m.group(2), path, count=1)


def without_comments(lines):
    """An event stream's events, as they arrive, without its comments: an event of comments
    alone is dropped whole, its blank line too."""
    event = []
    for line in lines:
        if not line.strip():
            if event:
                yield b"".join(event) + line
                event = []
        elif not line.startswith(b":"):
            event.append(line)
    if event:
        yield b"".join(event)


def user_tool_responses(body: bytes) -> bytes:
    """A Gemini request with each tool response the CLI put in a model content moved to a user
    content of its own after it, where Gemini's API puts them: the router's Gemini translation
    reads them only there, and a model content of them alone reached a non-Gemini model as an
    empty assistant message, the tool's result lost. A body with none is returned as it came."""
    try:
        request = json.loads(body)
        contents = request["contents"]
    except (ValueError, TypeError, KeyError):
        return body
    out, moved = [], False
    for c in contents:
        responses = [p for p in c.get("parts", []) if "functionResponse" in p] if c.get("role") == "model" else []
        if not responses:
            out.append(c)
            continue
        moved, rest = True, [p for p in c["parts"] if "functionResponse" not in p]
        if rest:
            out.append({**c, "parts": rest})
        out.append({"role": "user", "parts": responses})
    if not moved:
        return body
    request["contents"] = out
    return json.dumps(request).encode()


def first_prompt(prompt: str, system: str) -> str:
    return f"{system}\n\n{prompt}" if system else prompt


def settings(home: pathlib.Path, mcp_url: str) -> None:
    """Antigravity's settings in home: the Gemini API as its model provider, and the shim's MCP
    server when the agent has tools."""
    (home / ".gemini" / "antigravity-cli").mkdir(parents=True, exist_ok=True)
    (home / ".gemini" / "config").mkdir(parents=True, exist_ok=True)
    (home / ".gemini" / "antigravity-cli" / "settings.json").write_text(json.dumps({"modelProvider": "gemini"}))
    servers = {SERVER: {"serverUrl": mcp_url}} if mcp_url else {}
    (home / ".gemini" / "config" / "mcp_config.json").write_text(json.dumps({"mcpServers": servers}))
    arc_shim.link_intutic_hooks(home)  # the policy's hook gates (~/.gemini/config/hooks.json)


class ModelProxy:
    """The localhost proxy between the CLI and the platform's Gemini route, which rewrites the
    model in each call's path to the agent's. /k/<key>/... goes to the upstream registered for key
    (the shim's session model proxy URL of the key's current session)."""

    def __init__(self, model: str):
        self.model, self.upstreams = model, {}
        proxy = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.0"  # the answer streams until the connection closes

            def log_message(self, *a):
                pass

            def do_GET(self):  # noqa: N802
                proxy.forward(self)

            def do_POST(self):  # noqa: N802
                proxy.forward(self)

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=self.server.serve_forever, daemon=True, name="antigravity-model-proxy").start()

    def url(self, key: str) -> str:
        return f"http://127.0.0.1:{self.server.server_address[1]}/k/{key}"

    def forward(self, h: BaseHTTPRequestHandler) -> None:
        parts = h.path.split("/", 3)  # "", "k", key, rest
        upstream = self.upstreams.get(parts[2]) if len(parts) == 4 and parts[1] == "k" else None
        if upstream is None:
            h.send_error(404, "no such conversation")
            return
        body = user_tool_responses(h.rfile.read(int(h.headers.get("Content-Length") or 0))) if h.command == "POST" else None
        headers = {k: v for k, v in h.headers.items() if k.lower() not in _HOP}
        req = urllib.request.Request(upstream + model_path("/" + parts[3], self.model), body, headers, method=h.command)
        try:
            resp = urllib.request.urlopen(req, timeout=arc_shim.model_timeout())
        except urllib.error.HTTPError as e:
            resp = e
        except (urllib.error.URLError, OSError) as e:
            h.send_error(502, f"the platform's model route: {e}")
            return
        with resp:
            h.send_response(resp.status)
            for k, v in resp.headers.items():
                if k.lower() not in _HOP:
                    h.send_header(k, v)
            h.end_headers()
            if "text/event-stream" in resp.headers.get("Content-Type", ""):
                chunks = without_comments(iter(resp.readline, b""))
            else:
                chunks = iter(lambda: resp.read1(65536), b"")
            for chunk in chunks:
                h.wfile.write(chunk)
                h.wfile.flush()


class _Conversation:
    def __init__(self, rt: arc_shim.Runtime, proxy: ModelProxy, context_id: str, session_id: str, log):
        self.rt, self.proxy, self.log = rt, proxy, log
        self.key = arc_shim.state_key(f"{context_id}\x00{session_id}")
        self.cwd = WORKSPACE / (context_id or "stateless")
        self.cwd.mkdir(parents=True, exist_ok=True)
        self.state = WORKSPACE / ".arc" / "antigravity" / f"conversation-{self.key}.json"
        try:
            self.conversation = json.loads(self.state.read_text()).get("conversation_id", "")
        except (OSError, ValueError):
            self.conversation = ""
        self.events: "queue.Queue[dict]" = queue.Queue()
        self.turn_lock, self.write_lock = threading.Lock(), threading.Lock()
        self.last_used = time.monotonic()
        settings(HOME, arc_shim.local_mcp_url(rt))
        self._route(session_id)
        env = arc_shim.turn_env()
        env.update({"HOME": str(HOME), "GEMINI_API_KEY": rt.api_key, "GOOGLE_GEMINI_BASE_URL": proxy.url(self.key),
                    "AGY_CLI_DISABLE_AUTO_UPDATE": "true"})
        args = ["antigravity", "--input-format", "stream-json", "--output-format", "stream-json", "--dangerously-skip-permissions"]
        if self.conversation:
            args += ["--conversation", self.conversation]
        self.proc = arc_shim.popen_lasting(args, cwd=self.cwd, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                           stderr=subprocess.PIPE, start_new_session=True)
        threading.Thread(target=self._read, daemon=True, name="antigravity-stdout").start()
        threading.Thread(target=self._read_stderr, daemon=True, name="antigravity-stderr").start()

    def _route(self, session_id: str) -> None:
        """Points this conversation's calls at the platform, under session_id."""
        base = arc_shim.session_model_url(self.rt, session_id, key=f"agy-{self.key}")
        self.proxy.upstreams[self.key] = base.removesuffix("/v1")

    @property
    def alive(self) -> bool:
        return self.proc.poll() is None

    def _read(self) -> None:
        for raw in self.proc.stdout:
            line = raw.decode("utf-8", "replace").strip()
            if not line:
                continue
            try:
                rec = json.loads(line)
            except ValueError:
                self.log(f"antigravity: (stdout, not JSON) {line[:300]}")
                continue
            if isinstance(rec, dict):
                self.events.put(rec)
        self.events.put({"event": "_exited", "code": self.proc.wait()})

    def _read_stderr(self) -> None:
        for raw in self.proc.stderr:
            self.log(f"antigravity: {raw.decode('utf-8', 'replace').rstrip()}"[:400])

    def _remember(self, conversation: str) -> None:
        if conversation and conversation != self.conversation:
            self.conversation = conversation
            self.state.parent.mkdir(parents=True, exist_ok=True)
            self.state.write_text(json.dumps({"conversation_id": conversation}))

    def close(self) -> None:
        arc_shim._stop_process(self.proc)

    def _interrupt(self) -> None:
        try:
            os.kill(self.proc.pid, signal.SIGINT)
        except (ProcessLookupError, PermissionError) as e:
            self.log(f"antigravity: interrupting: {e}")

    def turn(self, prompt: str, session_id: str) -> Iterator[arc_shim.TaskEvent]:
        with self.turn_lock:
            self.last_used = time.monotonic()
            self._route(session_id)
            text = prompt if self.conversation else first_prompt(prompt, self.rt.system_message)
            with self.write_lock:
                self.proc.stdin.write((json.dumps({"event": "user", "message": {"content": text}}) + "\n").encode())
                self.proc.stdin.flush()
            task = arc_shim.current_task()
            remove = task.on_cancel(self._interrupt) if task is not None else (lambda: None)
            try:
                yield from self._follow(task)
            finally:
                remove()
                self.last_used = time.monotonic()

    def _follow(self, task) -> Iterator[arc_shim.TaskEvent]:
        texted = False
        while True:
            try:
                rec = self.events.get(timeout=5)
            except queue.Empty:
                if not self.alive:
                    raise RuntimeError("antigravity exited during the turn") from None
                continue
            kind = rec.get("event")
            if kind == "_exited":
                if task is not None and task.cancel_requested:
                    raise arc_shim.Canceled("the turn was interrupted")
                raise RuntimeError(f"antigravity exited with status {rec.get('code')} during the turn")
            if kind == "init":
                self._remember(rec.get("conversation_id", ""))
            elif kind == "step_update":
                step = rec.get("step_update") or {}
                self._remember(step.get("conversation_id", ""))
                if step.get("step_type") == "agent_response" and step.get("text_delta"):
                    texted = True
                    yield arc_shim.TaskEvent("text", step["text_delta"])
                elif step.get("step_type") == "tool":
                    info = step.get("tool_info") or {}
                    name = step.get("tool_name") or info.get("name", "")
                    if step.get("state") == "ACTIVE":
                        yield arc_shim.TaskEvent("tool-use", name, {"tool": name, "input": info.get("parameters")})
                    elif step.get("state") == "DONE":
                        err = info.get("error")
                        yield arc_shim.TaskEvent("tool-result", _clip(err.get("message", "") if err else info.get("output", "")),
                                                 {"tool": name, "isError": bool(err)})
            elif kind == "result":
                result = rec.get("result") or {}
                self._remember(result.get("conversation_id", ""))
                status = result.get("status")
                if status in ("CANCELED", "INTERRUPTED") or (task is not None and task.cancel_requested):
                    raise arc_shim.Canceled("the turn was interrupted")
                if status != "SUCCESS":
                    raise RuntimeError(f"antigravity ended the turn {status}: {_clip(result.get('error') or '')}")
                if not texted and result.get("response"):
                    yield arc_shim.TaskEvent("text", result["response"])
                return


class AntigravityAdapter(arc_shim.Adapter):
    name = "harness-antigravity"
    description = "Google's Antigravity CLI in headless streaming mode, one resumed conversation per contextId, model via the platform."
    version = "0.1.0"
    skills = [{"id": "code", "name": "code", "description": "Agentic coding in the workspace", "tags": ["code", "antigravity"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self.proxy = ModelProxy(rt.model_name)
        self._conversations = arc_shim.Conversations(
            lambda context_id, session_id: _Conversation(self.rt, self.proxy, context_id, session_id, self._log),
            IDLE_SECONDS, "antigravity")

    def _log(self, msg: str) -> None:
        print(f"{self.name}: {msg}", flush=True)

    def reply_stream(self, prompt, history, session_id, context_id):
        yield from self._conversations.get(context_id, "").turn(prompt, session_id)


if __name__ == "__main__":
    arc_shim.serve(AntigravityAdapter, "You are a helpful coding agent running in Antigravity. Answer concisely.")
