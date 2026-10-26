#!/usr/bin/env python3
"""harness-roocode: Roo Code's CLI (`roo`, the last release before the project was archived) on
arc-shim: one `roo --print --stdin-prompt-stream --output-format stream-json` per conversation,
kept running between its turns.

Roo's CLI takes its provider from a few flags that cannot name a custom endpoint; its stdin
stream's `start` command takes the task's whole configuration, so the conversation's first turn
in a process starts a task on the platform's model as Roo's OpenAI-compatible provider (the
session model URL, which adds the session header; the key the platform's placeholder: the guardian
holds the real one), and later turns are `message`s to it. A task resumed in a new process loses
that configuration, so a process starts a new task, the conversation so far before its first
prompt, from the conversation's transcript in the workspace. The bound tools are the shim's
localhost MCP server in the workspace's .roo/mcp.json, every tool allowed (the sandbox contains
the agent). Roo's tool uses and their results are the turn's steps, its `result` the answer; a
cancel is Roo's `cancel`.
"""

import json
import os
import pathlib
import queue
import subprocess
import threading
import time
import uuid

import arc_shim

WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
IDLE_SECONDS = 1800.0
_OUTPUT_LIMIT = 4000


def _clip(text) -> str:
    text = text if isinstance(text, str) else json.dumps(text)
    return text if len(text) <= _OUTPUT_LIMIT else text[:_OUTPUT_LIMIT] + "…"


def step(rec: dict):
    """The TaskEvent for one stream-json record, or None."""
    if rec.get("type") == "tool_use":
        use = rec.get("tool_use") or {}
        return arc_shim.TaskEvent("tool-use", str(use.get("name", "")), {"input": use.get("input"), "kind": rec.get("subtype")})
    if rec.get("type") == "tool_result":
        result = rec.get("tool_result") or {}
        return arc_shim.TaskEvent("tool-result", _clip(result.get("output", "")), {"tool": result.get("name")})
    return None


class _Conversation:
    def __init__(self, rt: arc_shim.Runtime, context_id: str, session_id: str, log):
        self.rt, self.log = rt, log
        self.cwd = WORKSPACE / (context_id or "stateless")
        self.cwd.mkdir(parents=True, exist_ok=True)
        key = arc_shim.state_key(session_id)
        home = self.cwd / ".arc" / f"home-{key}"
        home.mkdir(parents=True, exist_ok=True)
        self.transcript = arc_shim.Transcript(home / "transcript.jsonl")
        self.config = {"apiProvider": "openai", "openAiBaseUrl": arc_shim.session_model_url(rt, session_id),
                       "openAiModelId": rt.model_name, "openAiApiKey": rt.api_key}
        tools = arc_shim.local_mcp_url(rt)
        mcp = self.cwd / ".roo" / "mcp.json"
        if tools:
            mcp.parent.mkdir(parents=True, exist_ok=True)
            mcp.write_text(json.dumps({"mcpServers": {"agentidp": {"type": "streamable-http", "url": tools, "alwaysAllow": ["*"]}}}))
        elif mcp.exists():
            mcp.unlink()
        self.records: "queue.Queue[dict]" = queue.Queue()
        self.turn_lock = threading.Lock()
        self.write_lock = threading.Lock()
        self.last_used = time.monotonic()
        self.started = False
        env = arc_shim.turn_env()  # the starting turn's own variables too
        # A flag provider is required to start; the task's configuration replaces it.
        env.update({"HOME": str(home), "OPENAI_API_KEY": rt.api_key})
        args = ["roo", "--print", "--stdin-prompt-stream", "--output-format", "stream-json", "--provider", "openai-native",
                "--workspace", str(self.cwd)]
        self.proc = arc_shim.popen_lasting(args, cwd=self.cwd, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                           stderr=subprocess.PIPE, start_new_session=True)
        threading.Thread(target=self._read, daemon=True, name="roo-stdout").start()
        threading.Thread(target=self._read_stderr, daemon=True, name="roo-stderr").start()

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
                self.log(f"roo: (stdout, not JSON) {line[:300]}")
                continue
            if isinstance(rec, dict):
                self.records.put(rec)
        self.records.put({"type": "_exited", "code": self.proc.wait()})

    def _read_stderr(self) -> None:
        for raw in self.proc.stderr:
            self.log(f"roo: {raw.decode('utf-8', 'replace').rstrip()}"[:400])

    def _write(self, rec: dict) -> None:
        with self.write_lock:
            self.proc.stdin.write((json.dumps(rec) + "\n").encode())
            self.proc.stdin.flush()

    def close(self) -> None:
        arc_shim._stop_process(self.proc)

    def turn(self, prompt: str):
        with self.turn_lock:
            self.last_used = time.monotonic()
            request = f"turn-{uuid.uuid4()}"
            if self.started:
                self._write({"command": "message", "requestId": request, "prompt": prompt})
            else:
                self._write({"command": "start", "requestId": request, "taskId": str(uuid.uuid4()),
                             "prompt": self.transcript.preface(prompt), "configuration": self.config})
                self.started = True
            task = arc_shim.current_task()
            remove = task.on_cancel(self._cancel) if task is not None else (lambda: None)
            try:
                answer = yield from self._follow(task, request)
            finally:
                remove()
                self.last_used = time.monotonic()
            self.transcript.append(prompt, answer)

    def _cancel(self) -> None:
        try:
            self._write({"command": "cancel", "requestId": f"cancel-{uuid.uuid4()}"})
        except (BrokenPipeError, OSError) as e:
            self.log(f"roo: cancelling: {e}")

    def _follow(self, task, request: str):
        while True:
            try:
                rec = self.records.get(timeout=5)
            except queue.Empty:
                if not self.alive:
                    raise RuntimeError("roo exited during the turn") from None
                if task is not None and task.cancel_requested:
                    raise arc_shim.Canceled("the turn was cancelled")
                continue
            kind = rec.get("type")
            if kind == "_exited":
                raise RuntimeError(f"roo exited with status {rec.get('code')} during the turn")
            if kind == "control" and rec.get("subtype") == "error" and rec.get("requestId") == request:
                raise RuntimeError(f"roo refused the turn: {rec.get('content')} ({rec.get('code')})")
            if kind == "control" and rec.get("code") == "cancel_requested" and task is not None and task.cancel_requested:
                raise arc_shim.Canceled("the turn was cancelled")
            if kind == "result" and rec.get("requestId") == request:
                if task is not None and task.cancel_requested:
                    raise arc_shim.Canceled("the turn was cancelled")
                answer = str(rec.get("content") or "")
                yield arc_shim.TaskEvent("text", answer)
                return answer
            ev = step(rec)
            if ev is not None:
                yield ev


class RooCodeAdapter(arc_shim.Adapter):
    name = "harness-roocode"
    description = "Roo Code's CLI over its stdin stream, one task per conversation, model via the platform."
    version = "0.1.0"
    skills = [{"id": "code", "name": "code", "description": "Agentic coding in the workspace", "tags": ["code", "roo-code"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self._conversations = arc_shim.Conversations(
            lambda context_id, session_id: _Conversation(self.rt, context_id, session_id, self._log), IDLE_SECONDS, "roo")

    def _log(self, msg: str) -> None:
        print(f"{self.name}: {msg}", flush=True)

    def reply_stream(self, prompt, history, session_id, context_id):
        yield from self._conversations.get(context_id, session_id).turn(prompt)


if __name__ == "__main__":
    arc_shim.serve(RooCodeAdapter, "You are Roo, a software engineering agent. Work in the current directory and answer briefly.")
