"""arc_pi: Pi's RPC family on arc-shim. Pi (@earendil-works/pi-coding-agent) run as
`pi --mode rpc`: one process per conversation, kept running between its turns. A turn is one
`prompt` command written to the process's stdin; Pi's session events on stdout are the turn's
steps (text and thinking as they stream, tool executions and their results) until
`agent_settled` ends it. Cancelling the task sends Pi's `abort`; the process, and the
conversation, stay.

Each conversation has a Pi agent directory of its own in the workspace (PI_CODING_AGENT_DIR):
its models.json makes the platform's model a provider (the session header on every call, the
guardian holding the real key), its mcp.json the shim's localhost MCP server with its tools
offered to the model directly (Pi's default puts MCP tools behind Code Mode scripts), and its
sessions hold the conversation, which a new process resumes by its session id after a restart.
Pi asks a client to confirm only through extensions, and the image installs none; a dialog that
does come is answered (confirmed, or the first option), since the platform's sandbox contains
what Pi does.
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
# Each conversation's agent directory is its own: the hooks are linked there (arc_shim.wait_intutic_hooks).
arc_shim.HOOKS_LINKED_BY_FAMILY = True
PROVIDER = "agentidp"
_OUTPUT_LIMIT = 4000


def _clip(text) -> str:
    text = text if isinstance(text, str) else json.dumps(text)
    return text if len(text) <= _OUTPUT_LIMIT else text[:_OUTPUT_LIMIT] + "…"


def _result_text(result) -> str:
    """The text of a tool execution's result ({"content": [{"type": "text", ...}]})."""
    if isinstance(result, dict):
        content = result.get("content")
        if isinstance(content, list):
            return "".join(c.get("text", "") for c in content if isinstance(c, dict) and c.get("type") == "text")
    return result if isinstance(result, str) else json.dumps(result)


class _Conversation:
    def __init__(self, rt: arc_shim.Runtime, context_id: str, session_id: str, log):
        self.rt, self.log = rt, log
        self.cwd = WORKSPACE / (context_id or "stateless")
        self.cwd.mkdir(parents=True, exist_ok=True)
        key = arc_shim.state_key(session_id)
        agent_dir = self.cwd / ".arc" / f"pi-{key}"
        agent_dir.mkdir(parents=True, exist_ok=True)
        provider = {"baseUrl": rt.model_base_url, "apiKey": rt.api_key, "authHeader": True, "api": "openai-completions",
                    "models": [{"id": rt.model_name, "name": rt.model_name, "contextWindow": 131072}]}
        if session_id:
            provider["headers"] = rt.model_headers(session_id)
        (agent_dir / "models.json").write_text(json.dumps({"providers": {PROVIDER: provider}}))
        tools = arc_shim.local_mcp_url(rt)
        servers = {"agentidp": {"url": tools, "exposure": "direct"}} if tools else {}
        (agent_dir / "mcp.json").write_text(json.dumps({"mcpServers": servers, "autoEnableCodemode": False}))
        self.events: "queue.Queue[dict]" = queue.Queue()
        self.turn_lock = threading.Lock()
        self.write_lock = threading.Lock()
        self.last_used = time.monotonic()
        # The policy's hook gate, an extension Pi loads from its agent directory's extensions/.
        arc_shim.link_intutic_hooks(agent_dir, remap={".pi/agent": agent_dir})
        env = arc_shim.turn_env()  # the starting turn's own variables too
        env.update({"PI_CODING_AGENT_DIR": str(agent_dir), "PI_OFFLINE": "1", "PI_SKIP_VERSION_CHECK": "1", "PI_TELEMETRY": "0"})
        # The same session id for the conversation in every process: Pi creates it, or resumes it.
        pi_session = str(uuid.uuid5(uuid.NAMESPACE_URL, f"agentidp:{context_id}:{session_id}"))
        args = ["pi", "--mode", "rpc", "--provider", PROVIDER, "--model", rt.model_name, "--session-id", pi_session,
                "--session-dir", str(agent_dir / "sessions"), "--offline"]
        if rt.system_message:
            args += ["--append-system-prompt", rt.system_message]
        self.proc = arc_shim.popen_lasting(args, cwd=self.cwd, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                           stderr=subprocess.PIPE, start_new_session=True)
        threading.Thread(target=self._read, daemon=True, name="pi-stdout").start()
        threading.Thread(target=self._read_stderr, daemon=True, name="pi-stderr").start()

    @property
    def alive(self) -> bool:
        return self.proc.poll() is None

    def _read(self) -> None:
        # Records split on LF only (Pi's framing: a JSON string may hold U+2028), read as bytes.
        for raw in self.proc.stdout:
            line = raw.decode("utf-8", "replace").strip()
            if not line:
                continue
            try:
                rec = json.loads(line)
            except ValueError:
                self.log(f"pi: (stdout, not JSON) {line[:300]}")
                continue
            if isinstance(rec, dict):
                if rec.get("type") == "extension_ui_request":
                    self._answer_dialog(rec)
                else:
                    self.events.put(rec)
        self.events.put({"type": "_exited", "code": self.proc.wait()})

    def _read_stderr(self) -> None:
        for raw in self.proc.stderr:
            self.log(f"pi: {raw.decode('utf-8', 'replace').rstrip()}"[:400])

    def _write(self, rec: dict) -> None:
        with self.write_lock:
            self.proc.stdin.write((json.dumps(rec) + "\n").encode())
            self.proc.stdin.flush()

    def _answer_dialog(self, req: dict) -> None:
        method = req.get("method")
        if method == "confirm":
            self._write({"type": "extension_ui_response", "id": req.get("id"), "confirmed": True})
        elif method == "select":
            options = req.get("options") or []
            first = options[0] if options else None
            value = first.get("value", first.get("label")) if isinstance(first, dict) else first
            self._write({"type": "extension_ui_response", "id": req.get("id"),
                         **({"value": value} if value is not None else {"cancelled": True})})
        elif method in ("input", "editor"):
            self._write({"type": "extension_ui_response", "id": req.get("id"), "cancelled": True})

    def close(self) -> None:
        arc_shim._stop_process(self.proc)

    def turn(self, prompt: str) -> Iterator[arc_shim.TaskEvent]:
        with self.turn_lock:
            self.last_used = time.monotonic()
            while not self.events.empty():
                self.events.get_nowait()
            request = f"prompt-{uuid.uuid4()}"
            self._write({"id": request, "type": "prompt", "message": prompt})
            task = arc_shim.current_task()
            remove = task.on_cancel(self._abort) if task is not None else (lambda: None)
            try:
                yield from self._follow(task, request)
            finally:
                remove()
                self.last_used = time.monotonic()

    def _abort(self) -> None:
        try:
            self._write({"type": "abort"})
        except (BrokenPipeError, OSError) as e:
            self.log(f"pi: aborting: {e}")

    def _follow(self, task, request: str) -> Iterator[arc_shim.TaskEvent]:
        error = ""
        while True:
            try:
                rec = self.events.get(timeout=5)
            except queue.Empty:
                if not self.alive:
                    raise RuntimeError("pi exited during the turn") from None
                continue
            kind = rec.get("type")
            if kind == "_exited":
                raise RuntimeError(f"pi exited with status {rec.get('code')} during the turn")
            if kind == "response" and rec.get("id") == request:
                if not rec.get("success"):
                    raise RuntimeError(f"pi refused the prompt: {rec.get('error')}")
                if (rec.get("data") or {}).get("disposition") == "handled":
                    return  # no run starts for it
            elif kind == "message_update":
                ev = rec.get("assistantMessageEvent") or {}
                if ev.get("type") == "text_delta":
                    yield arc_shim.TaskEvent("text", ev.get("delta", ""))
                elif ev.get("type") == "thinking_delta":
                    yield arc_shim.TaskEvent("thinking", ev.get("delta", ""))
            elif kind == "message_end":
                msg = rec.get("message") or {}
                if msg.get("role") == "assistant" and msg.get("stopReason") == "error":
                    error = str(msg.get("errorMessage") or "the model call failed")
            elif kind == "tool_execution_start":
                yield arc_shim.TaskEvent("tool-use", rec.get("toolName", ""), {"tool": rec.get("toolName"), "id": rec.get("toolCallId"),
                                                                            "input": rec.get("args")})
            elif kind == "tool_execution_end":
                yield arc_shim.TaskEvent("tool-result", _clip(_result_text(rec.get("result"))),
                                         {"id": rec.get("toolCallId"), "isError": bool(rec.get("isError"))})
            elif kind == "agent_settled":
                if rec.get("aborted") or (task is not None and task.cancel_requested):
                    raise arc_shim.Canceled("the turn was aborted")
                if error:
                    raise RuntimeError(f"pi ended the turn on an error: {_clip(error)}")
                return


class PiAdapter(arc_shim.Adapter):
    name = "harness-pi"
    description = "Pi, a coding agent, in RPC mode, one resumed session per contextId, model via the platform."
    version = "0.1.0"
    skills = [{"id": "code", "name": "code", "description": "Agentic coding in the workspace", "tags": ["code", "pi"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self._conversations = arc_shim.Conversations(
            lambda context_id, session_id: _Conversation(self.rt, context_id, session_id, self._log), IDLE_SECONDS, "pi")

    def _log(self, msg: str) -> None:
        print(f"{self.name}: {msg}", flush=True)

    def reply_stream(self, prompt, history, session_id, context_id):
        yield from self._conversations.get(context_id, session_id).turn(prompt)
