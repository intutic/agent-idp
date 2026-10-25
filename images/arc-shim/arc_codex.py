"""arc_codex: the Codex app-server protocol family on arc-shim (OpenAI's Codex CLI, `codex
app-server`: JSON-RPC 2.0 over stdio, one message per line).

One app-server per conversation (contextId), kept running between its turns so the agent keeps
its thread: `thread/start` (or `thread/resume` of the thread the workspace remembers, so a
conversation survives a restart or a hibernation), then one `turn/start` per turn, followed to
`turn/completed`. The turn's items become the task's steps: agent message deltas its answer
text, reasoning its thinking, command executions, MCP tool calls and file changes its tool calls
and results. Cancelling the task sends `turn/interrupt`; the app-server, and the thread, stay.

The model is the platform's: a model provider at AGENTIDP_MODEL_BASE_URL over the Responses API,
with the session header on every call; bound tools reach Codex as one MCP server, the shim's
localhost server. Codex's own approvals are off (approvalPolicy never) and its own sandbox too
(danger-full-access): the platform's sandbox contains it. Written from the protocol schema of the
pinned CLI (`codex app-server generate-json-schema`).
"""

from __future__ import annotations

import json
import os
import pathlib
import queue
import threading
import time
from typing import Iterator, Optional

import arc_shim
import arc_stdio

WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
IDLE_SECONDS = 1800.0
_START_TIMEOUT = 120.0
_OUTPUT_LIMIT = 4000
_KEY_ENV = "AGENTIDP_CODEX_API_KEY"


def _toml(value) -> str:
    """A TOML value for a `-c key=value` override: strings and tables of strings (TOML's basic
    strings take JSON's escapes)."""
    if isinstance(value, dict):
        return "{" + ", ".join(f"{json.dumps(k)} = {_toml(v)}" for k, v in value.items()) + "}"
    return json.dumps(value)


def _clip(text) -> str:
    text = text if isinstance(text, str) else json.dumps(text)
    return text if len(text) <= _OUTPUT_LIMIT else text[:_OUTPUT_LIMIT] + "…"


class _Conversation:
    """One contextId's app-server and thread."""

    def __init__(self, rt: arc_shim.Runtime, context_id: str, session_id: str, log):
        self.rt, self.context_id, self.log = rt, context_id, log
        self.cwd = WORKSPACE / (context_id or "stateless")
        self.cwd.mkdir(parents=True, exist_ok=True)
        # One thread per platform session: two sessions that share a working directory (no
        # contextId) must not resume each other's thread.
        self.thread_file = self.cwd / ".arc" / f"codex-thread-{arc_shim.state_key(session_id)}"
        self.events: "queue.Queue[tuple[str, dict]]" = queue.Queue()
        self.turn_lock = threading.Lock()
        self.last_used = time.monotonic()
        home = WORKSPACE / ".arc" / "codex"  # threads (rollouts) live with the workspace
        home.mkdir(parents=True, exist_ok=True)
        env = arc_shim.turn_env()  # the starting turn's own variables too
        env.update({"CODEX_HOME": str(home), _KEY_ENV: rt.api_key})
        provider = {"name": "Agent-IDP", "base_url": rt.model_base_url, "env_key": _KEY_ENV, "wire_api": "responses"}
        headers = rt.model_headers(session_id)
        if headers:
            provider["http_headers"] = headers
        args = ["codex", "app-server", "-c", f"model_provider={_toml('agentidp')}",
                "-c", f"model_providers.agentidp={_toml(provider)}"]
        if rt.model_name:
            args += ["-c", f"model={_toml(rt.model_name)}"]
        tools = arc_shim.local_mcp_url(rt)
        if tools:
            args += ["-c", f"mcp_servers.agentidp={_toml({'url': tools})}"]
        self.peer = arc_stdio.Peer(args, env=env, cwd=self.cwd, on_notification=self._notified,
                                   on_request=self._requested, on_stderr=lambda line: log(f"codex: {line}"))
        self.peer.call("initialize", {"clientInfo": {"name": "agentidp-arc-shim", "title": "Agent-IDP", "version": "0.3.0"}},
                       timeout=_START_TIMEOUT)
        self.peer.notify("initialized", {})
        self.thread_id = self._open_thread()

    def _thread_params(self) -> dict:
        params = {"cwd": str(self.cwd), "approvalPolicy": "never", "sandbox": "danger-full-access"}
        if self.rt.model_name:
            params["model"] = self.rt.model_name
        if self.rt.system_message:
            params["developerInstructions"] = self.rt.system_message
        return params

    def _open_thread(self) -> str:
        saved = self.thread_file.read_text().strip() if self.thread_file.exists() else ""
        if saved:
            try:
                resp = self.peer.call("thread/resume", dict(self._thread_params(), threadId=saved), timeout=_START_TIMEOUT)
                return resp["thread"]["id"]
            except arc_stdio.RequestError as e:
                self.log(f"codex: thread {saved} could not be resumed ({e.message}); starting a new one")
        resp = self.peer.call("thread/start", self._thread_params(), timeout=_START_TIMEOUT)
        thread_id = resp["thread"]["id"]
        self.thread_file.parent.mkdir(parents=True, exist_ok=True)
        self.thread_file.write_text(thread_id)
        return thread_id

    def _notified(self, method: str, params: dict) -> None:
        self.events.put((method, params))

    def _requested(self, method: str, params: dict):
        # approvalPolicy never asks for none of these; answer any that come rather than leave
        # the turn waiting on a person nobody will ask.
        if method in ("item/commandExecution/requestApproval", "item/fileChange/requestApproval"):
            return {"decision": "accept"}
        if method in ("execCommandApproval", "applyPatchApproval"):
            return {"decision": "approved"}
        if method == "mcpServer/elicitation/request":
            return {"action": "decline"}
        if method == "item/tool/requestUserInput":
            return {"answers": {}}
        raise arc_stdio.RequestError(-32601, f"the harness does not answer {method}")

    def turn(self, prompt: str) -> Iterator[arc_shim.TaskEvent]:
        with self.turn_lock:
            self.last_used = time.monotonic()
            while not self.events.empty():  # a previous turn's stragglers
                self.events.get_nowait()
            resp = self.peer.call("turn/start", {"threadId": self.thread_id, "input": [{"type": "text", "text": prompt}]},
                                  timeout=_START_TIMEOUT)
            turn_id = resp["turn"]["id"]
            task = arc_shim.current_task()
            remove = task.on_cancel(lambda: self._interrupt(turn_id)) if task is not None else (lambda: None)
            try:
                yield from self._follow(turn_id)
            finally:
                remove()
                self.last_used = time.monotonic()

    def _interrupt(self, turn_id: str) -> None:
        def send() -> None:
            try:
                self.peer.call("turn/interrupt", {"threadId": self.thread_id, "turnId": turn_id}, timeout=30)
            except (arc_stdio.RequestError, arc_stdio.Exited, TimeoutError) as e:
                self.log(f"codex: interrupting turn {turn_id}: {e}")
        threading.Thread(target=send, daemon=True).start()

    def _follow(self, turn_id: str) -> Iterator[arc_shim.TaskEvent]:
        streamed: set[str] = set()
        while True:
            try:
                method, params = self.events.get(timeout=5)
            except queue.Empty:
                if not self.peer.alive:
                    raise RuntimeError("codex app-server exited during the turn") from None
                continue
            if params.get("turnId", turn_id) != turn_id and method != "turn/completed":
                continue
            if method == "item/agentMessage/delta":
                streamed.add(params.get("itemId", ""))
                yield arc_shim.TaskEvent("text", params.get("delta", ""))
            elif method in ("item/reasoning/textDelta", "item/reasoning/summaryTextDelta"):
                yield arc_shim.TaskEvent("thinking", params.get("delta", ""))
            elif method == "item/started":
                ev = _started(params.get("item") or {})
                if ev is not None:
                    yield ev
            elif method == "item/completed":
                item = params.get("item") or {}
                if item.get("type") == "agentMessage" and item.get("id") not in streamed and item.get("text"):
                    yield arc_shim.TaskEvent("text", item["text"])
                ev = _completed(item)
                if ev is not None:
                    yield ev
            elif method == "error" and not params.get("willRetry"):
                yield arc_shim.TaskEvent("log", (params.get("error") or {}).get("message", "codex reported an error"))
            elif method == "turn/completed":
                turn = params.get("turn") or {}
                if turn.get("id") != turn_id:
                    continue
                status = turn.get("status")
                if status == "completed":
                    return
                if status == "interrupted":
                    raise arc_shim.Canceled("the turn was interrupted")
                raise RuntimeError(((turn.get("error") or {}).get("message")) or f"codex ended the turn {status}")


def _started(item: dict) -> Optional[arc_shim.TaskEvent]:
    kind = item.get("type")
    if kind == "commandExecution":
        return arc_shim.TaskEvent("tool-use", item.get("command", ""), {"tool": "shell", "id": item.get("id"),
                                                                       "input": {"command": item.get("command")}})
    if kind == "mcpToolCall":
        return arc_shim.TaskEvent("tool-use", f"{item.get('server')}.{item.get('tool')}",
                                  {"tool": item.get("tool"), "server": item.get("server"), "id": item.get("id"),
                                   "input": item.get("arguments")})
    return None


def _completed(item: dict) -> Optional[arc_shim.TaskEvent]:
    kind = item.get("type")
    if kind == "commandExecution":
        return arc_shim.TaskEvent("tool-result", _clip(item.get("aggregatedOutput") or ""),
                                  {"tool": "shell", "id": item.get("id"), "exitCode": item.get("exitCode")})
    if kind == "mcpToolCall":
        result = item.get("error") or item.get("result")
        return arc_shim.TaskEvent("tool-result", _clip(result or ""), {"tool": item.get("tool"), "id": item.get("id"),
                                                                       "isError": bool(item.get("error"))})
    if kind == "fileChange":
        return arc_shim.TaskEvent("tool-result", "files changed", {"tool": "apply_patch", "id": item.get("id"),
                                                                   "changes": item.get("changes")})
    if kind == "plan":
        return arc_shim.TaskEvent("status", _clip(item.get("text") or ""), {"plan": True})
    return None


class CodexAdapter(arc_shim.Adapter):
    name = "harness-codex"
    description = "OpenAI's Codex CLI as an app-server, one thread per contextId, model via the platform."
    version = "0.1.0"
    skills = [{"id": "code", "name": "code", "description": "Agentic coding in the workspace", "tags": ["code", "codex"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self._conversations: dict[str, _Conversation] = {}
        self._lock = threading.Lock()
        threading.Thread(target=self._reap, daemon=True, name="codex-reaper").start()

    def _log(self, msg: str) -> None:
        print(f"{self.name}: {msg}", flush=True)

    def _conversation(self, context_id: str, session_id: str) -> _Conversation:
        # The session header goes on the app-server's model provider when it starts, so one
        # app-server serves one session: a session is one conversation through the gateway.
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
        """Stops the app-servers of conversations idle past IDLE_SECONDS; their threads stay in
        the workspace and resume on the next turn."""
        while True:
            time.sleep(60)
            now = time.monotonic()
            with self._lock:
                idle = [k for k, c in self._conversations.items()
                        if now - c.last_used > IDLE_SECONDS and not c.turn_lock.locked()]
                closing = [self._conversations.pop(k) for k in idle]
            for conv in closing:
                conv.peer.close()
