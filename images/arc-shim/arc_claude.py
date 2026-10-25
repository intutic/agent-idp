"""arc_claude: the Claude Code stream-json family on arc-shim. Anthropic's Claude Code CLI, run
as `claude -p --input-format stream-json --output-format stream-json`: one process per
conversation, kept running between its turns. A turn is one user message written to the
process's stdin; the CLI's messages on stdout are the turn's steps (partial text and thinking as
they stream, tool uses and their results) until its `result` message ends the turn. Cancelling
the task sends the CLI's interrupt control request; the process, and the conversation, stay.

The CLI's own session id is kept in the workspace, so a conversation resumes (`--resume`) after
a restart or a hibernation. The model is the platform's (ANTHROPIC_BASE_URL at the guardian,
which LiteLLM's /v1/messages serves for any provider); bound tools reach the CLI as one MCP
server, the shim's localhost server, and only it (--strict-mcp-config). Permission prompts are
skipped: nothing answers them, and the platform's sandbox contains what the CLI does.
"""

from __future__ import annotations

import json
import os
import pathlib
import queue
import subprocess
import threading
import time
import uuid
from typing import Iterator

import arc_shim

WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
IDLE_SECONDS = 1800.0
_OUTPUT_LIMIT = 4000


def _clip(text) -> str:
    text = text if isinstance(text, str) else json.dumps(text)
    return text if len(text) <= _OUTPUT_LIMIT else text[:_OUTPUT_LIMIT] + "…"


def _block_text(content) -> str:
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "".join(b.get("text", "") for b in content if isinstance(b, dict) and b.get("type") == "text")
    return ""


class _Conversation:
    def __init__(self, rt: arc_shim.Runtime, context_id: str, session_id: str, log):
        self.rt, self.log = rt, log
        self.cwd = WORKSPACE / (context_id or "stateless")
        self.cwd.mkdir(parents=True, exist_ok=True)
        self.session_file = self.cwd / ".arc" / f"claude-session-{arc_shim.state_key(session_id)}"
        self.messages: "queue.Queue[dict]" = queue.Queue()
        self.turn_lock = threading.Lock()
        self.write_lock = threading.Lock()
        self.last_used = time.monotonic()
        base = rt.model_base_url
        if base.endswith("/v1"):
            base = base[: -len("/v1")]  # the CLI appends /v1/messages itself
        env = arc_shim.turn_env()  # the starting turn's own variables too
        env.pop("ANTHROPIC_API_KEY", None)
        env.update({
            "ANTHROPIC_BASE_URL": base,
            # ANTHROPIC_AUTH_TOKEN goes out as `Authorization: Bearer`, which the guardian replaces
            # with the platform's LiteLLM key; ANTHROPIC_API_KEY would go out as `x-api-key`, a
            # header the guardian leaves alone and LiteLLM would read first.
            "ANTHROPIC_AUTH_TOKEN": rt.api_key,
            "ANTHROPIC_MODEL": rt.model_name,
            "ANTHROPIC_SMALL_FAST_MODEL": rt.model_name,
            "DISABLE_TELEMETRY": "1", "DISABLE_ERROR_REPORTING": "1", "DISABLE_AUTOUPDATER": "1",
            "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
            # A call the guardian holds for approval may wait a long time (contract 0.3, §3a).
            "API_TIMEOUT_MS": str(24 * 3600 * 1000),
        })
        headers = rt.model_headers(session_id)
        if headers:
            env["ANTHROPIC_CUSTOM_HEADERS"] = "\n".join(f"{k}: {v}" for k, v in headers.items())
        args = ["claude", "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
                "--include-partial-messages", "--dangerously-skip-permissions"]
        if rt.system_message:
            args += ["--append-system-prompt", rt.system_message]
        tools = arc_shim.local_mcp_url(rt)
        if tools:
            args += ["--mcp-config", json.dumps({"mcpServers": {"agentidp": {"type": "http", "url": tools}}}), "--strict-mcp-config"]
        saved = self.session_file.read_text().strip() if self.session_file.exists() else ""
        if saved:
            args += ["--resume", saved]
        self.proc = subprocess.Popen(args, cwd=self.cwd, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                     stderr=subprocess.PIPE, text=True, bufsize=1, start_new_session=True)
        threading.Thread(target=self._read, daemon=True).start()
        threading.Thread(target=self._read_stderr, daemon=True).start()

    @property
    def alive(self) -> bool:
        return self.proc.poll() is None

    def _read(self) -> None:
        for line in self.proc.stdout:
            line = line.strip()
            if not line:
                continue
            try:
                msg = json.loads(line)
            except ValueError:
                self.log(f"claude: (stdout, not JSON) {line[:300]}")
                continue
            if isinstance(msg, dict):
                if msg.get("type") == "system" and msg.get("subtype") == "init" and msg.get("session_id"):
                    self.session_file.parent.mkdir(parents=True, exist_ok=True)
                    self.session_file.write_text(msg["session_id"])
                self.messages.put(msg)
        self.messages.put({"type": "_exited", "code": self.proc.wait()})

    def _read_stderr(self) -> None:
        for line in self.proc.stderr:
            # Warnings, chiefly `[claude-code:unrecognized_model]` for a name it does not know,
            # harmless behind LiteLLM.
            self.log(f"claude: {line.rstrip()}"[:400])

    def _write(self, msg: dict) -> None:
        with self.write_lock:
            self.proc.stdin.write(json.dumps(msg) + "\n")
            self.proc.stdin.flush()

    def close(self) -> None:
        arc_shim._stop_process(self.proc)

    def turn(self, prompt: str) -> Iterator[arc_shim.TaskEvent]:
        with self.turn_lock:
            self.last_used = time.monotonic()
            while not self.messages.empty():
                self.messages.get_nowait()
            self._write({"type": "user", "message": {"role": "user", "content": [{"type": "text", "text": prompt}]},
                         "parent_tool_use_id": None})
            task = arc_shim.current_task()
            remove = task.on_cancel(self._interrupt) if task is not None else (lambda: None)
            try:
                yield from self._follow(task)
            finally:
                remove()
                self.last_used = time.monotonic()

    def _interrupt(self) -> None:
        try:
            self._write({"type": "control_request", "request_id": str(uuid.uuid4()), "request": {"subtype": "interrupt"}})
        except (BrokenPipeError, OSError) as e:
            self.log(f"claude: interrupting: {e}")

    def _follow(self, task) -> Iterator[arc_shim.TaskEvent]:
        streamed = False
        while True:
            try:
                msg = self.messages.get(timeout=5)
            except queue.Empty:
                if not self.alive:
                    raise RuntimeError("claude exited during the turn") from None
                continue
            kind = msg.get("type")
            if kind == "_exited":
                raise RuntimeError(f"claude exited with status {msg.get('code')} during the turn")
            if kind == "stream_event":
                ev = msg.get("event") or {}
                delta = ev.get("delta") or {}
                if ev.get("type") == "content_block_delta" and delta.get("type") == "text_delta":
                    streamed = True
                    yield arc_shim.TaskEvent("text", delta.get("text", ""))
                elif ev.get("type") == "content_block_delta" and delta.get("type") == "thinking_delta":
                    yield arc_shim.TaskEvent("thinking", delta.get("thinking", ""))
            elif kind == "assistant":
                for block in (msg.get("message") or {}).get("content") or []:
                    if block.get("type") == "tool_use":
                        yield arc_shim.TaskEvent("tool-use", block.get("name", ""), {"tool": block.get("name"), "id": block.get("id"),
                                                                                    "input": block.get("input")})
            elif kind == "user":
                content = (msg.get("message") or {}).get("content")
                for block in content if isinstance(content, list) else []:
                    if isinstance(block, dict) and block.get("type") == "tool_result":
                        yield arc_shim.TaskEvent("tool-result", _clip(_block_text(block.get("content"))),
                                                 {"id": block.get("tool_use_id"), "isError": bool(block.get("is_error"))})
            elif kind == "result":
                if task is not None and task.cancel_requested:
                    raise arc_shim.Canceled("the turn was interrupted")
                if msg.get("is_error") or msg.get("subtype") != "success":
                    # The CLI's failure is its result's text; stderr is warnings.
                    raise RuntimeError(f"claude ended the turn {msg.get('subtype')}: {_clip(msg.get('result') or '')}")
                if not streamed and msg.get("result"):
                    yield arc_shim.TaskEvent("text", msg["result"])
                return


class ClaudeCodeAdapter(arc_shim.Adapter):
    name = "harness-claudecode"
    description = "Claude Code (Anthropic's CLI) in stream-json mode, one resumed session per contextId, model via the platform."
    version = "0.5.0"
    skills = [{"id": "code", "name": "code", "description": "Agentic coding in the workspace", "tags": ["code", "claude-code"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self._conversations: dict[str, _Conversation] = {}
        self._lock = threading.Lock()
        threading.Thread(target=self._reap, daemon=True, name="claude-reaper").start()

    def _log(self, msg: str) -> None:
        print(f"{self.name}: {msg}", flush=True)

    def _conversation(self, context_id: str, session_id: str) -> _Conversation:
        key = f"{context_id or 'stateless'}\x00{session_id}"
        with self._lock:
            conv = self._conversations.get(key)
            if conv is not None and conv.alive:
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
                conv.close()
