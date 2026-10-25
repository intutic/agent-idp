"""arc_trueforge: TrueForge (truefoundry/trueforge, MIT) as an Agent Runtime Contract harness on
arc-shim. TrueForge is itself an agent server with an HTTP API: sessions, turns streamed as
server-sent events, cancel. This adapter runs it in the harness's own container, on localhost
only, in its standalone mode (one process, SQLite under the workspace so its sessions survive a
hibernation), and drives it:

  - one TrueForge session per conversation (contextId and platform session), its id kept in the
    workspace; the agent spec is inline: the platform's system message as its instructions, the
    platform's model, the bound tools;
  - the model is a TrueForge `custom` (OpenAI-compatible) provider per platform session, at
    arc_shim.session_model_url, which adds the session header to TrueForge's model calls;
  - the bound tools are one `remote` MCP server, the shim's localhost server, preloaded so the
    model sees them up front;
  - a turn is `POST /api/v1/sessions/{id}/turns` with stream: its events become the task's steps
    (text and reasoning deltas, tool calls, tool responses) until `turn.done`; cancelling the task
    cancels the session's running turn.

TrueForge's own sandbox, web search, user questions and generative UI are off: the platform's
sandbox contains the agent, the sandbox has no route out, and a task's caller answers nothing
mid-turn. Model calls held for approval are the guardian's (contract 0.3, §3a).
"""

from __future__ import annotations

import json
import os
import pathlib
import subprocess
import threading
import time
import urllib.error
import urllib.request
from typing import Iterator, Optional

import arc_shim

WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
PORT = int(os.environ.get("TRUEFORGE_PORT", "8791"))
BASE = f"http://127.0.0.1:{PORT}"
TOOLS_SERVER = "agentidp-tools"
MODEL = "agent-model"
_START_TIMEOUT = 120.0
_OUTPUT_LIMIT = 4000


def _clip(text) -> str:
    text = text if isinstance(text, str) else json.dumps(text)
    return text if len(text) <= _OUTPUT_LIMIT else text[:_OUTPUT_LIMIT] + "…"


class TrueForgeError(RuntimeError):
    def __init__(self, status: int, body: str):
        super().__init__(f"TrueForge answered {status}: {body[:400]}")
        self.status = status


def _api(method: str, path: str, body: Optional[dict] = None, timeout: float = 60) -> dict:
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(BASE + path, data=data, method=method, headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read()
    except urllib.error.HTTPError as e:
        raise TrueForgeError(e.code, e.read().decode(errors="replace")) from e
    doc = json.loads(raw) if raw else {}
    # The API wraps every response body in "data".
    return doc.get("data", doc) if isinstance(doc, dict) else {}


def _text(content) -> str:
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "".join(p.get("text", "") for p in content if isinstance(p, dict))
    return ""


class _Server:
    """The TrueForge process: started once, restarted if it dies."""

    def __init__(self, log):
        self.log = log
        self.proc: Optional[subprocess.Popen] = None
        self.lock = threading.Lock()

    def ensure(self) -> None:
        with self.lock:
            if self.proc is not None and self.proc.poll() is None:
                return
            state = WORKSPACE / ".arc"
            state.mkdir(parents=True, exist_ok=True)
            # TrueForge refuses outbound URLs to private hosts by default; its model (the session
            # proxy) and its tools (the shim's MCP server) are both on localhost, and the
            # sandbox's own network policy is what bounds where the agent can reach.
            # TrueForge gives a model call two minutes for its headers and between chunks; a call
            # gets the turn's timeout instead (contract 0.3, ARC-16).
            model_ms = str(int(arc_shim.model_timeout() * 1000))
            env = dict(os.environ, HOST="127.0.0.1", PORT=str(PORT), STANDALONE="true",
                       SQLITE_PATH=str(state / "trueforge.db"), OUTBOUND_URL_ALLOWED_HOSTS='["127.0.0.1"]',
                       MODEL_HTTP_HEADERS_TIMEOUT_MS=model_ms, MODEL_HTTP_BODY_TIMEOUT_MS=model_ms)
            self.proc = subprocess.Popen(["trueforge", "--port", str(PORT)], env=env, cwd=str(WORKSPACE),
                                         stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, start_new_session=True)
            threading.Thread(target=self._relay, args=(self.proc,), daemon=True).start()
            deadline = time.monotonic() + _START_TIMEOUT
            while time.monotonic() < deadline:
                if self.proc.poll() is not None:
                    raise RuntimeError(f"trueforge exited with status {self.proc.returncode} while starting")
                try:
                    _api("GET", "/healthz", timeout=2)
                    return
                except (OSError, TrueForgeError, ValueError):
                    time.sleep(0.5)
            raise RuntimeError(f"trueforge was not healthy within {_START_TIMEOUT:g}s")

    def _relay(self, proc: subprocess.Popen) -> None:
        for line in proc.stdout:
            self.log(f"trueforge: {line.rstrip()}"[:400])


class TrueForgeAdapter(arc_shim.Adapter):
    name = "harness-trueforge"
    description = "TrueForge, TrueFoundry's agent server, one session per contextId, model via the platform."
    version = "0.1.0"
    skills = [{"id": "agent", "name": "agent", "description": "A TrueForge agent with the bound tools", "tags": ["trueforge"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self.server = _Server(self._log)
        self._lock = threading.Lock()
        self._sessions: dict[str, str] = {}
        self._providers: set[str] = set()
        self._tools_registered = False

    def _log(self, msg: str) -> None:
        print(f"{self.name}: {msg}", flush=True)

    def _create(self, kind: str, manifest: dict) -> None:
        """Creates a model provider or MCP server; one that exists (a restarted container on its
        old database) is replaced."""
        try:
            _api("POST", f"/api/v1/settings/{kind}", {"manifest": manifest})
        except TrueForgeError as e:
            if e.status != 409:
                raise
            _api("DELETE", f"/api/v1/settings/{kind}/{manifest['name']}")
            _api("POST", f"/api/v1/settings/{kind}", {"manifest": manifest})

    def _provider(self, session_id: str) -> str:
        name = f"agentidp-{arc_shim.state_key(session_id)}"
        if name not in self._providers:
            self._create("model-providers", {
                "type": "custom", "name": name, "base_url": arc_shim.session_model_url(self.rt, session_id),
                "auth": {"api_key": self.rt.api_key},
                "models": [{"name": MODEL, "model_id": self.rt.model_name or "default", "properties": {}}],
            })
            self._providers.add(name)
        return name

    def _tools(self) -> list[dict]:
        url = arc_shim.local_mcp_url(self.rt)
        if not url:
            return []
        if not self._tools_registered:
            self._create("mcp-servers", {"type": "remote", "name": TOOLS_SERVER, "url": url,
                                         "description": "The tools the platform bound to this agent."})
            self._tools_registered = True
        return [{"name": TOOLS_SERVER, "preload": True}]

    def _session(self, context_id: str, session_id: str) -> str:
        key = f"{context_id or 'stateless'}\x00{session_id}"
        cwd = WORKSPACE / (context_id or "stateless")
        saved = cwd / ".arc" / f"trueforge-session-{arc_shim.state_key(session_id)}"
        with self._lock:
            self.server.ensure()
            # This process's model proxy and tools server listen on ports a restart changes, and
            # TrueForge's database outlives the process: register both (again) before a saved
            # session is used, or it calls the last process's ports.
            provider = self._provider(session_id)
            tools = self._tools()
            if key in self._sessions:
                return self._sessions[key]
            if saved.exists():
                existing = saved.read_text().strip()
                try:
                    _api("GET", f"/api/v1/sessions/{existing}")
                    self._sessions[key] = existing
                    return existing
                except TrueForgeError:
                    self._log(f"session {existing} is gone; starting a new one")
            spec = {
                "model": {"name": f"{provider}/{MODEL}"},
                "mcp_servers": tools,
                "config": {"sandbox": {"enabled": False}, "ask_user_questions": {"enabled": False},
                           "web_search": {"enabled": False}, "generative_ui": {"enabled": False}},
            }
            if self.rt.system_message:
                spec["instructions"] = self.rt.system_message
            created = _api("POST", "/api/v1/sessions", {"agent": {"spec": spec}})
            sid = created.get("id")
            if not sid:
                raise RuntimeError(f"TrueForge created a session without an id: {json.dumps(created)[:300]}")
            saved.parent.mkdir(parents=True, exist_ok=True)
            saved.write_text(sid)
            self._sessions[key] = sid
            return sid

    def reply_stream(self, prompt, history, session_id, context_id) -> Iterator[arc_shim.TaskEvent]:
        sid = self._session(context_id, session_id)
        task = arc_shim.current_task()

        def cancel() -> None:
            try:
                _api("POST", f"/api/v1/sessions/{sid}/cancel", {})
            except (OSError, TrueForgeError) as e:
                self._log(f"cancelling session {sid}: {e}")

        remove = task.on_cancel(cancel) if task is not None else (lambda: None)
        try:
            yield from self._turn(sid, prompt, task)
        finally:
            remove()

    def _turn(self, sid: str, prompt: str, task) -> Iterator[arc_shim.TaskEvent]:
        body = json.dumps({"input": [{"type": "user.message", "content": prompt}], "stream": True}).encode()
        req = urllib.request.Request(f"{BASE}/api/v1/sessions/{sid}/turns", data=body, method="POST",
                                     headers={"Content-Type": "application/json", "Accept": "text/event-stream"})
        streamed = False
        try:
            resp = urllib.request.urlopen(req, timeout=None)
        except urllib.error.HTTPError as e:
            raise TrueForgeError(e.code, e.read().decode(errors="replace")) from e
        with resp:
            for raw in resp:
                line = raw.decode(errors="replace").strip()
                if not line.startswith("data:"):
                    continue
                try:
                    ev = json.loads(line[5:].strip())
                except ValueError:
                    continue
                kind = ev.get("type")
                if kind == "model.message.delta":
                    if ev.get("reasoning_content"):
                        yield arc_shim.TaskEvent("thinking", ev["reasoning_content"])
                    if ev.get("content"):
                        streamed = True
                        yield arc_shim.TaskEvent("text", ev["content"])
                elif kind == "model.message":
                    for call in ev.get("tool_calls") or []:
                        fn = call.get("function") or {}
                        yield arc_shim.TaskEvent("tool-use", fn.get("name") or call.get("name", ""),
                                                 {"tool": fn.get("name") or call.get("name"), "id": call.get("id"),
                                                  "input": fn.get("arguments") or call.get("arguments")})
                elif kind == "tool.response":
                    yield arc_shim.TaskEvent("tool-result", _clip(ev.get("content", "")), {"id": ev.get("tool_call_id")})
                elif kind == "turn.done":
                    state = ev.get("state") or {}
                    status = state.get("status")
                    if status == "done":
                        if not streamed:
                            text = _text((state.get("output") or {}).get("content"))
                            if text:
                                yield arc_shim.TaskEvent("text", text)
                        return
                    if status == "cancelled":
                        raise arc_shim.Canceled("the turn was cancelled")
                    raise RuntimeError(state.get("message") or f"TrueForge ended the turn {status}")
        if task is not None and task.cancel_requested:
            raise arc_shim.Canceled("the turn was cancelled")
        raise RuntimeError("TrueForge closed the turn's stream before it ended")
