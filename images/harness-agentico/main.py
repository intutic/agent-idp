#!/usr/bin/env python3
"""harness-agentico: DoorDash's Agentic Orchestrator (`agentico`) on arc-shim, its supervisor
driven over the server's REST and SSE API, OpenCode its provider.

Each conversation runs `agentico server` of its own, kept between its turns: a supervisor holds one
conversation at a time, so a server per conversation keeps conversations apart. The server's
runtime directory is a HOME in the workspace (its config, its feature state, its supervisor
transcript), so a conversation goes on after a restart. Its provider is OpenCode, configured in
that HOME with the platform's model (the session model URL, which adds the session header; the key
the platform's placeholder: the guardian holds the real one) for the supervisor and every phase,
and with the bound tools at the shim's localhost MCP server. When the working directory is a git
repository, it is registered as the server's repository, so the supervisor can start features in
it.

A turn is one supervisor message. Its transcript records are the turn's steps (assistant text,
tool uses and their results); a turn ends with the supervisor's turn outcome. A permission request
or a question from the supervisor stops the turn for its caller (input-required, as TrueForge's
tool approvals do): approve or deny a permission; a question is answered with text. A cancel
interrupts the supervisor's turn.
"""

import hashlib
import json
import os
import pathlib
import queue
import subprocess
import threading
import time
import urllib.error
import urllib.request
import uuid

import arc_shim

WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
IDLE_SECONDS = 1800.0
READY_SECONDS = 120.0
_OUTPUT_LIMIT = 4000
_DONE = ("completed", "interrupted", "failed")


def _clip(text) -> str:
    text = text if isinstance(text, str) else json.dumps(text)
    return text if len(text) <= _OUTPUT_LIMIT else text[:_OUTPUT_LIMIT] + "…"


def _port(key: str) -> int:
    """A conversation's own server port, the same in every process: 20000-39999."""
    return 20000 + int.from_bytes(hashlib.sha256(key.encode()).digest()[:4], "big") % 20000


def opencode_config(base_url: str, model: str, api_key: str, mcp_url: str) -> dict:
    """OpenCode's config: the platform's model as its only provider, the bound tools at mcp_url."""
    config = {
        "$schema": "https://opencode.ai/config.json",
        "provider": {"agentidp": {"npm": "@ai-sdk/openai-compatible", "name": "Agent-IDP",
                                  "options": {"baseURL": base_url, "apiKey": api_key},
                                  "models": {model: {"name": model, "tool_call": True}}}},
        "model": f"agentidp/{model}", "small_model": f"agentidp/{model}",
        "autoupdate": False, "share": "disabled",
        "permission": {"edit": "allow", "bash": "allow", "webfetch": "allow"},
    }
    if mcp_url:
        config["mcp"] = {"agentidp": {"type": "remote", "url": mcp_url, "enabled": True}}
    return config


def agentico_config(model: str, repo: str) -> str:
    """agentico's config (YAML is a superset of JSON): every phase on the platform's model, through
    OpenCode (a slash-form id), and the working directory as its repository when it is one."""
    phase = f"agentidp/{model}"
    config = {"defaults": {"models": {p: phase for p in ("inquiry", "research", "planning", "implementation",
                                                          "review", "utilities", "kb_build")}},
              "repos": {pathlib.Path(repo).name: {"path": repo}} if repo else {},
              "observability": {"events": True}}
    return json.dumps(config, indent=2)


def answer_for(request: dict, reply: list) -> tuple:
    """The (route, body) that answers a pending supervisor request with the caller's reply parts:
    a permission is allowed once on an "approve" verdict and denied otherwise; a question gets the
    caller's text for each of its questions."""
    verdict, text = "", ""
    for part in reply or []:
        data = part.get("data") if isinstance(part, dict) else None
        if isinstance(data, dict):
            given = data.get("agentidp.input") or data
            verdict = str(given.get("verdict", verdict))
            text = str(given.get("answer", text))
        elif isinstance(part, dict) and part.get("text"):
            text = text or str(part["text"])
    ids = {k: request[k] for k in ("request_id", "session_id") if request.get(k)}
    if request.get("questions"):
        answers = {str(q.get("index", i + 1)): text for i, q in enumerate(request["questions"])}
        return "/api/v1/prompts/ask-user/answer", {**ids, "answers": answers}
    decision = "allow_once" if verdict.lower() in ("approve", "approved", "allow", "yes") else "deny"
    return "/api/v1/permissions/answer", {**ids, "decision": decision}


def step(record: dict):
    """The TaskEvents for one supervisor transcript record."""
    kind, out = record.get("kind"), []
    for m in record.get("messages") or []:
        text = m.get("text") or ""
        if kind == "assistant" and text:
            out.append(arc_shim.TaskEvent("text", text))
        elif kind == "tool_use":
            out.append(arc_shim.TaskEvent("tool-use", str(m.get("tool_name") or m.get("name") or text),
                                          {"input": m.get("input"), "id": m.get("tool_use_id")}))
        elif kind == "tool_result":
            out.append(arc_shim.TaskEvent("tool-result", _clip(text or m.get("output", "")), {"id": m.get("tool_use_id")}))
        elif kind in ("note", "marker") and text:
            out.append(arc_shim.TaskEvent("log", _clip(text)))
    return out


class _Conversation:
    def __init__(self, rt: arc_shim.Runtime, context_id: str, session_id: str, log):
        self.rt, self.log = rt, log
        self.cwd = WORKSPACE / (context_id or "stateless")
        self.cwd.mkdir(parents=True, exist_ok=True)
        key = arc_shim.state_key(session_id)
        self.home = self.cwd / ".arc" / f"agentico-{key}"
        self.runtime = self.home / ".agentic-orchestrator"
        self.runtime.mkdir(parents=True, exist_ok=True)
        config_dir = self.home / ".config" / "opencode"
        config_dir.mkdir(parents=True, exist_ok=True)
        (config_dir / "opencode.json").write_text(json.dumps(opencode_config(
            arc_shim.session_model_url(rt, session_id), rt.model_name, rt.api_key, arc_shim.local_mcp_url(rt))))
        repo = str(self.cwd) if (self.cwd / ".git").exists() else ""
        config = self.runtime / "config.yaml"
        config.write_text(agentico_config(rt.model_name, repo))
        self.turn_lock = threading.Lock()
        self.last_used = time.monotonic()
        self.settings_done = False
        env = arc_shim.turn_env()
        env.update({"HOME": str(self.home), "AGENTICO_RUNTIME_DIR": str(self.runtime),
                    "OPENCODE_DISABLE_AUTOUPDATE": "true", "OPENCODE_DISABLE_LSP_DOWNLOAD": "true"})
        discovery = self.runtime / ".agentico-server.json"
        discovery.unlink(missing_ok=True)  # the one a stopped server left names its old token
        port = _port(context_id + "\x00" + session_id)
        args = ["agentico", "server", "--listen", f"127.0.0.1:{port}", "--updates", "off",
                "--providers", "opencode", "--config", str(config), "--state-dir", str(self.runtime / "features")]
        self.proc = arc_shim.popen_lasting(args, cwd=self.cwd, env=env, stdin=subprocess.DEVNULL,
                                           stdout=subprocess.PIPE, stderr=subprocess.STDOUT, start_new_session=True)
        threading.Thread(target=self._relay, daemon=True, name="agentico-log").start()
        deadline = time.monotonic() + READY_SECONDS
        while not discovery.exists():
            if not self.alive:
                raise RuntimeError(f"agentico exited with status {self.proc.returncode} before it was ready")
            if time.monotonic() > deadline:
                raise RuntimeError(f"agentico was not ready within {READY_SECONDS:.0f}s")
            time.sleep(0.5)
        found = json.loads(discovery.read_text())
        self.base, self.token = found["base_url"].rstrip("/"), found["auth_token"]

    @property
    def alive(self) -> bool:
        return self.proc.poll() is None

    def _relay(self) -> None:
        for raw in self.proc.stdout:
            self.log(f"agentico: {raw.decode('utf-8', 'replace').rstrip()}"[:400])

    def close(self) -> None:
        arc_shim._stop_process(self.proc)

    def api(self, method: str, path: str, body=None, timeout: float = 30.0) -> dict:
        headers = {"Authorization": f"Bearer {self.token}", "Accept": "application/json", "X-Agentico-Client": "local"}
        data = None
        if body is not None:
            headers["Content-Type"] = "application/json"
            data = json.dumps(body).encode()
        req = urllib.request.Request(self.base + path, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                raw = resp.read()
        except urllib.error.HTTPError as e:
            raise RuntimeError(f"agentico {method} {path}: {e.code} {e.read().decode(errors='replace')[:300]}") from None
        return json.loads(raw) if raw else {}

    def events(self, after: int, epoch: str, out: "queue.Queue", stop: threading.Event) -> None:
        """Reads the supervisor's event stream after seq into out until stop, reconnecting as it ends."""
        while not stop.is_set():
            path = f"/api/v1/supervisor/events?after={after}" + (f"&epoch={epoch}" if epoch else "")
            req = urllib.request.Request(self.base + path, headers={"Authorization": f"Bearer {self.token}", "Accept": "text/event-stream"})
            try:
                with urllib.request.urlopen(req, timeout=60) as resp:
                    for raw in resp:
                        if stop.is_set():
                            return
                        line = raw.decode("utf-8", "replace").strip()
                        if not line.startswith("data:"):
                            continue
                        try:
                            ev = json.loads(line[5:].strip())
                        except ValueError:
                            continue
                        after = max(after, int(ev.get("seq") or 0))
                        out.put(ev)
            except (urllib.error.URLError, OSError, TimeoutError) as e:
                if stop.is_set() or not self.alive:
                    return
                self.log(f"agentico: the event stream ended ({e}); reconnecting")
                time.sleep(1)

    def turn(self, prompt: str):
        with self.turn_lock:
            self.last_used = time.monotonic()
            state = self.api("GET", "/api/v1/supervisor/state")["state"]
            if not self.settings_done:
                if state["settings"].get("harness") != "opencode" or state["settings"].get("model") != f"agentidp/{self.rt.model_name}":
                    state = self.api("PATCH", "/api/v1/supervisor/settings", {
                        "request_id": f"settings-{uuid.uuid4().hex[:12]}", "expected_generation": state["generation"],
                        "harness": "opencode", "model": f"agentidp/{self.rt.model_name}"})["state"]
                self.settings_done = True
            events: "queue.Queue" = queue.Queue()
            stop = threading.Event()
            threading.Thread(target=self.events, args=(state["head_seq"], state.get("stream_epoch", ""), events, stop),
                             daemon=True, name="agentico-events").start()
            task = arc_shim.current_task()
            remove = task.on_cancel(self._interrupt) if task is not None else (lambda: None)
            try:
                message = (self.rt.system_message + "\n\n" + prompt) if state["head_seq"] == 0 and self.rt.system_message else prompt
                sent = self.api("POST", "/api/v1/supervisor/messages", {"text": message, "client_message_id": uuid.uuid4().hex})
                answer = yield from self._follow(events, task, int(sent["record"]["seq"]))
            finally:
                stop.set()
                remove()
                self.last_used = time.monotonic()
            return answer

    def _interrupt(self) -> None:
        try:
            self.api("POST", "/api/v1/supervisor/interrupt", {})
        except RuntimeError as e:
            self.log(f"agentico: interrupting: {e}")

    def _follow(self, events: "queue.Queue", task, sent_seq: int):
        answer, answered, started = [], set(), False
        while True:
            try:
                ev = events.get(timeout=5)
            except queue.Empty:
                if not self.alive:
                    raise RuntimeError("agentico exited during the turn") from None
                continue
            if ev.get("kind") == "record":
                record = ev.get("record") or {}
                if int(record.get("seq") or 0) <= sent_seq:
                    continue
                for out in step(record):
                    if out.kind == "text":
                        answer.append(out.text)
                    yield out
                continue
            if ev.get("kind") != "state":
                continue
            state = ev.get("state") or {}
            for request in state.get("pending_requests") or []:
                rid = request.get("request_id") or request.get("id")
                if rid in answered or task is None:
                    continue
                answered.add(rid)
                reply = task.ask({"kind": "question" if request.get("questions") else "permission", "tool": request.get("tool_name"),
                                  "input": request.get("input"), "summary": request.get("summary"),
                                  "questions": request.get("questions")})
                if reply is None:
                    raise arc_shim.Canceled("the turn ended while the supervisor waited for an answer")
                route, body = answer_for(request, reply)
                self.api("POST", route, body)
            head, active = int(state.get("head_seq") or 0), state.get("lifecycle") in ("running", "starting")
            started = started or (head >= sent_seq and active)
            # An interrupted turn ends with no record of its own: head_seq stays at its message, so
            # having seen it run is what tells its end from the previous turn's idle state.
            if (head > sent_seq or started) and not active and state.get("last_turn_outcome") in _DONE:
                outcome = state["last_turn_outcome"]
                if outcome == "interrupted" or (task is not None and task.cancel_requested):
                    raise arc_shim.Canceled("the supervisor's turn was interrupted")
                if outcome == "failed":
                    raise RuntimeError(f"agentico: the supervisor's turn failed: {_clip(state.get('failure') or '')}")
                return "\n".join(answer)


class AgenticoAdapter(arc_shim.Adapter):
    name = "harness-agentico"
    description = "DoorDash's Agentic Orchestrator, its supervisor on OpenCode, one server per contextId, model via the platform."
    version = "0.1.0"
    skills = [{"id": "orchestrate", "name": "orchestrate", "description": "Supervised multi-phase coding workflows",
               "tags": ["code", "agentico"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self._conversations = arc_shim.Conversations(
            lambda context_id, session_id: _Conversation(self.rt, context_id, session_id, self._log), IDLE_SECONDS, "agentico")

    def _log(self, msg: str) -> None:
        print(f"{self.name}: {msg}", flush=True)

    def reply_stream(self, prompt, history, session_id, context_id):
        yield from self._conversations.get(context_id, session_id).turn(prompt)


if __name__ == "__main__":
    arc_shim.serve(AgenticoAdapter, "You are a software engineering supervisor. Work in the current directory and answer briefly.")
