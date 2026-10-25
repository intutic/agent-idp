"""arc_acp: the Agent Client Protocol family on arc-shim. ACP is JSON-RPC 2.0 over an agent's
stdio, one message per line (agentclientprotocol.com); many coding CLIs speak it. This adapter
is the ACP client: one agent process per conversation, `session/new` (or `session/load` of the
session the workspace remembers, when the agent can), one `session/prompt` per turn, its
`session/update` notifications the task's steps, `session/cancel` to cancel.

Configured by environment, so one image serves any ACP agent (a HarnessClass per CLI sets these
in its defaults.env):

    ACP_COMMAND          the agent's command line (shell words), e.g. "qwen --acp --auth-type openai"
    ACP_BASE_URL_ENV     the env var the agent reads its OpenAI-compatible base URL from (OPENAI_BASE_URL)
    ACP_API_KEY_ENV      ... its API key (OPENAI_API_KEY; the platform's placeholder, the guardian holds the key)
    ACP_MODEL_ENV        ... its model name (OPENAI_MODEL)
    ACP_SYSTEM_FILE      a file in the working directory the agent reads as standing instructions
                         (QWEN.md, AGENTS.md); unset, the system message opens the first prompt
    ACP_AUTH_METHOD      the authMethod id to authenticate with when the agent asks (default: the
                         first it offers whose id names openai)

The model base URL handed to the agent is a localhost proxy that adds the session header to its
calls (arc_shim.session_model_url), since an ACP agent has no way to be told to. Bound tools
reach the agent as one MCP server, the shim's localhost server, over HTTP. Permission requests
are granted (the platform's sandbox contains the agent); the agent's file system and terminal
stay its own (the client advertises neither capability).
"""

from __future__ import annotations

import os
import pathlib
import queue
import shlex
import threading
import time
from typing import Iterator

import arc_shim
import arc_stdio

WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
PROTOCOL_VERSION = 1
IDLE_SECONDS = 1800.0
_START_TIMEOUT = 120.0
_MCP_READY_TIMEOUT = 30.0
_OUTPUT_LIMIT = 4000


def _clip(text: str) -> str:
    return text if len(text) <= _OUTPUT_LIMIT else text[:_OUTPUT_LIMIT] + "…"


def _content_text(content) -> str:
    """The text of an ACP content block, or of a tool call's content list."""
    if isinstance(content, dict):
        if content.get("type") == "text":
            return content.get("text", "")
        if content.get("type") == "content":
            return _content_text(content.get("content"))
        if content.get("type") == "diff":
            return f"diff {content.get('path', '')}"
        return ""
    if isinstance(content, list):
        return "\n".join(t for t in (_content_text(c) for c in content) if t)
    return ""


class _Conversation:
    def __init__(self, rt: arc_shim.Runtime, context_id: str, session_id: str, log):
        self.rt, self.log = rt, log
        self.cwd = WORKSPACE / (context_id or "stateless")
        self.cwd.mkdir(parents=True, exist_ok=True)
        # One saved session per platform session: two sessions that share a working directory (no
        # contextId) must not load each other's agent session.
        self.session_file = self.cwd / ".arc" / f"acp-session-{arc_shim.state_key(session_id)}"
        self.events: "queue.Queue[dict]" = queue.Queue()
        self.turn_lock = threading.Lock()
        self.last_used = time.monotonic()
        self.loading = False
        self.instructed = False
        env = arc_shim.turn_env()  # the starting turn's own variables too
        env[os.environ.get("ACP_BASE_URL_ENV", "OPENAI_BASE_URL")] = arc_shim.session_model_url(rt, session_id)
        env[os.environ.get("ACP_API_KEY_ENV", "OPENAI_API_KEY")] = rt.api_key
        if rt.model_name:
            env[os.environ.get("ACP_MODEL_ENV", "OPENAI_MODEL")] = rt.model_name
        command = shlex.split(os.environ.get("ACP_COMMAND", "qwen --acp --auth-type openai"))
        self.peer = arc_stdio.Peer(command, env=env, cwd=self.cwd, on_notification=self._notified,
                                   on_request=self._requested, on_stderr=lambda line: log(f"acp: {line}"))
        init = self.peer.call("initialize", {"protocolVersion": PROTOCOL_VERSION,
                                             "clientCapabilities": {"fs": {"readTextFile": False, "writeTextFile": False}, "terminal": False}},
                              timeout=_START_TIMEOUT)
        self.capabilities = init.get("agentCapabilities") or {}
        self.auth_methods = [m.get("id") for m in init.get("authMethods") or [] if isinstance(m, dict)]
        self._write_instructions()
        self.acp_session = self._open_session()

    def _write_instructions(self) -> None:
        name = os.environ.get("ACP_SYSTEM_FILE", "")
        if name and self.rt.system_message:
            (self.cwd / name).write_text(self.rt.system_message + "\n")
            self.instructed = True

    def _mcp_servers(self) -> list[dict]:
        url = arc_shim.local_mcp_url(self.rt)
        if not url:
            return []
        return [{"type": "http", "name": "agentidp", "url": url, "headers": []}]

    def _call_authed(self, method: str, params: dict):
        try:
            return self.peer.call(method, params, timeout=_START_TIMEOUT)
        except arc_stdio.RequestError as e:
            if "auth" not in e.message.lower() or not self.auth_methods:
                raise
            method_id = os.environ.get("ACP_AUTH_METHOD") or next(
                (m for m in self.auth_methods if m and "openai" in m.lower()), self.auth_methods[0])
            self.peer.call("authenticate", {"methodId": method_id}, timeout=_START_TIMEOUT)
            return self.peer.call(method, params, timeout=_START_TIMEOUT)

    def _open_session(self) -> str:
        session = self._session()
        if self._mcp_servers():
            # The agent connects its MCP servers in the background; its model is offered no bound
            # tool until it has listed them, so the first prompt waits for that (bounded).
            if not arc_shim.wait_local_mcp_listed(self.listed_before, _MCP_READY_TIMEOUT):
                self.log(f"acp: the agent had not listed its bound tools within {_MCP_READY_TIMEOUT:g}s; prompting without waiting further")
        return session

    def _session(self) -> str:
        self.listed_before = arc_shim.local_mcp_listings()
        params = {"cwd": str(self.cwd), "mcpServers": self._mcp_servers()}
        saved = self.session_file.read_text().strip() if self.session_file.exists() else ""
        if saved and self.capabilities.get("loadSession"):
            self.loading = True  # the agent replays the session's history: not this turn's steps
            try:
                self._call_authed("session/load", dict(params, sessionId=saved))
                self.instructed = True
                return saved
            except arc_stdio.RequestError as e:
                self.log(f"acp: session {saved} could not be loaded ({e.message}); starting a new one")
            finally:
                self.loading = False
        session = self._call_authed("session/new", params)["sessionId"]
        self.session_file.parent.mkdir(parents=True, exist_ok=True)
        self.session_file.write_text(session)
        return session

    def _notified(self, method: str, params: dict) -> None:
        if method == "session/update" and not self.loading:
            self.events.put(params.get("update") or {})

    def _requested(self, method: str, params: dict):
        if method == "session/request_permission":
            options = params.get("options") or []
            for kind in ("allow_always", "allow_once"):
                for o in options:
                    if o.get("kind") == kind:
                        return {"outcome": {"outcome": "selected", "optionId": o.get("optionId")}}
            if options:
                return {"outcome": {"outcome": "selected", "optionId": options[0].get("optionId")}}
            return {"outcome": {"outcome": "cancelled"}}
        raise arc_stdio.RequestError(-32601, f"the harness does not answer {method}")

    def turn(self, prompt: str) -> Iterator[arc_shim.TaskEvent]:
        with self.turn_lock:
            self.last_used = time.monotonic()
            while not self.events.empty():
                self.events.get_nowait()
            if not self.instructed and self.rt.system_message:
                prompt = f"{self.rt.system_message}\n\n{prompt}"
                self.instructed = True
            outcome: dict = {}

            def run() -> None:
                try:
                    outcome["result"] = self.peer.call("session/prompt", {"sessionId": self.acp_session,
                                                                           "prompt": [{"type": "text", "text": prompt}]})
                except Exception as e:  # noqa: BLE001 - reported by the turn below
                    outcome["error"] = e
                finally:
                    self.events.put({"sessionUpdate": "_done"})

            task = arc_shim.current_task()
            remove = task.on_cancel(lambda: self._cancel()) if task is not None else (lambda: None)
            threading.Thread(target=run, daemon=True).start()
            try:
                yield from self._follow()
            finally:
                remove()
                self.last_used = time.monotonic()
            if "error" in outcome:
                raise RuntimeError(f"the agent failed the prompt: {outcome['error']}") from outcome["error"]
            reason = (outcome.get("result") or {}).get("stopReason")
            if reason == "cancelled":
                raise arc_shim.Canceled("the agent cancelled the turn")
            if reason == "refusal":
                raise RuntimeError("the agent refused the prompt")

    def _cancel(self) -> None:
        try:
            self.peer.notify("session/cancel", {"sessionId": self.acp_session})
        except arc_stdio.Exited as e:
            self.log(f"acp: cancelling: {e}")

    def _follow(self) -> Iterator[arc_shim.TaskEvent]:
        while True:
            try:
                update = self.events.get(timeout=5)
            except queue.Empty:
                if not self.peer.alive:
                    raise RuntimeError("the ACP agent exited during the turn") from None
                continue
            kind = update.get("sessionUpdate")
            if kind == "_done":
                return
            if kind == "agent_message_chunk":
                text = _content_text(update.get("content"))
                if text:
                    yield arc_shim.TaskEvent("text", text)
            elif kind == "agent_thought_chunk":
                text = _content_text(update.get("content"))
                if text:
                    yield arc_shim.TaskEvent("thinking", text)
            elif kind == "tool_call":
                yield arc_shim.TaskEvent("tool-use", update.get("title", ""), {"id": update.get("toolCallId"),
                                                                             "kind": update.get("kind"), "input": update.get("rawInput")})
            elif kind == "tool_call_update" and update.get("status") in ("completed", "failed"):
                text = _content_text(update.get("content")) or str(update.get("rawOutput") or "")
                yield arc_shim.TaskEvent("tool-result", _clip(text), {"id": update.get("toolCallId"), "status": update.get("status")})
            elif kind == "plan":
                entries = update.get("entries") or []
                yield arc_shim.TaskEvent("status", "; ".join(e.get("content", "") for e in entries if isinstance(e, dict)), {"plan": entries})


class AcpAdapter(arc_shim.Adapter):
    name = os.environ.get("ACP_HARNESS_NAME", "harness-acp")
    description = "An Agent Client Protocol agent, one session per contextId, model via the platform."
    version = "0.1.0"
    skills = [{"id": "code", "name": "code", "description": "Agentic coding in the workspace", "tags": ["code", "acp"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self._conversations: dict[str, _Conversation] = {}
        self._lock = threading.Lock()
        threading.Thread(target=self._reap, daemon=True, name="acp-reaper").start()

    def _log(self, msg: str) -> None:
        print(f"{self.name}: {msg}", flush=True)

    def _conversation(self, context_id: str, session_id: str) -> _Conversation:
        key = f"{context_id or 'stateless'}\x00{session_id}"
        with self._lock:
            conv = self._conversations.get(key)
            if conv is not None and conv.peer.alive:
                return conv
            conv = _Conversation(self.rt, context_id, session_id, self._log)
            self._conversations[key] = conv
            return conv

    def reply_stream(self, prompt, history, session_id, context_id):
        yield from self._conversation(context_id, session_id).turn(prompt)

    def _reap(self) -> None:
        while True:
            time.sleep(60)
            now = time.monotonic()
            with self._lock:
                idle = [k for k, c in self._conversations.items()
                        if now - c.last_used > IDLE_SECONDS and not c.turn_lock.locked()]
                closing = [self._conversations.pop(k) for k in idle]
            for conv in closing:
                conv.peer.close()
