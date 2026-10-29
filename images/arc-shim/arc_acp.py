"""arc_acp: the Agent Client Protocol family on arc-shim. ACP is JSON-RPC 2.0 over an agent's
stdio, one message per line (agentclientprotocol.com); many coding CLIs speak it. This adapter
is the ACP client: one agent process per conversation, `session/new` (or `session/load` of the
session the workspace remembers, when the agent can), one `session/prompt` per turn, its
`session/update` notifications the task's steps, `session/cancel` to cancel.

Configured by environment, so one image serves any ACP agent (a HarnessClass per CLI sets these
in its defaults.env; images/harness-acp-base is the image to build FROM):

    ACP_COMMAND          the agent's command line (shell words), e.g. "qwen --acp --auth-type openai"
    ACP_HARNESS_NAME     the name the agent card gives (default harness-<the command's program>)
    ACP_PROTOCOL         the model API the agent speaks: openai (default; base URL ends /v1),
                         anthropic or gemini (the base URL without /v1: the CLI adds its own path)
    ACP_BASE_URL_ENV     the env var the agent reads its model's base URL from (by protocol:
                         OPENAI_BASE_URL, ANTHROPIC_BASE_URL, GOOGLE_GEMINI_BASE_URL)
    ACP_API_KEY_ENV      ... its API key (OPENAI_API_KEY, ANTHROPIC_API_KEY, GEMINI_API_KEY; the
                         platform's placeholder: the guardian holds the key)
    ACP_MODEL_ENV        ... its model name (OPENAI_MODEL, ANTHROPIC_MODEL, GEMINI_MODEL)
    ACP_SYSTEM_FILE      a file in the working directory the agent reads as standing instructions
                         (QWEN.md, AGENTS.md); unset, the system message opens the first prompt
    ACP_AUTH_METHOD      the authMethod id to authenticate with when the agent asks (default: the
                         first it offers whose id names openai, else its first)
    ACP_CONFIG_TEMPLATE  a file in the image the agent's own config is rendered from, for a CLI that
                         reads its model endpoint (or MCP servers) from a file, not its env
    ACP_CONFIG_PATH      where the rendered config goes: ~/... (the agent's HOME) or relative to its
                         working directory. With a template, each conversation's agent gets a HOME
                         of its own in the workspace, since its model URL is its session's
    ACP_MCP              session (default): the bound tools' MCP server goes in session/new;
                         config: the CLI refuses that, and the config template names {mcp_url}
                         (served even with no tools bound, so the template can always name it)
    ACP_PRESTART         a command (shell words) started before the agent, for a CLI that needs a
                         server of its own beside it (a gateway); its port is {port}, and the
                         agent starts once something listens there. Stopped with the agent
    ACP_PRESTART_STATE   ~/path: the prestart server's state. When the server will not start on it
                         (it exits before it is ready, attempt after attempt), the state is moved
                         aside (renamed, never deleted) and the server starts on fresh state; the
                         conversation goes on, the conversation so far in the agent's next prompt.
                         Gives the agent a HOME of the conversation's own, as a config template does
    ACP_PRESTART_READY   URLs (space-separated) the prestart server answers 200 on once it is ready,
                         when listening is not yet ready (OpenClaw's Gateway binds before its agent
                         is prepared): the agent starts once every one does
    ACP_MAX_LIVE         at most this many conversations' agents (and prestart servers) are kept
                         running; a new one stops the least recently used idle one first, which
                         resumes its session when its conversation comes back. Default: no limit

The template, ACP_COMMAND, ACP_PRESTART and ACP_PRESTART_READY may name {base_url}, {api_key}, {model}, {mcp_url}, {cwd}, {home}
and {port}: the agent's model URL, key and model name (as ACP_PROTOCOL forms them), the bound
tools' MCP URL ("" when none are bound, except with ACP_MCP=config), its working directory and
HOME, and a local port of the conversation's own (the same in every process, as the model and MCP
URLs are, so a config rendered after a restart is the one rendered before it).

The model base URL handed to the agent is a localhost proxy that adds the session header to its
calls (arc_shim.session_model_url), since an ACP agent has no way to be told to. Bound tools
reach the agent as one MCP server, the shim's localhost server, over HTTP; a task that adds tools
restarts the conversation's agent, which loads its session again (arc_shim.Conversations).
Permission requests are granted (the platform's sandbox contains the agent); the agent's file
system and terminal stay its own (the client advertises neither capability).
"""

from __future__ import annotations

import collections
import os
import pathlib
import queue
import re
import shlex
import socket
import subprocess
import threading
import time
import urllib.request
from typing import Iterator

import arc_shim
import arc_stdio

WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
PROTOCOL_VERSION = 1
IDLE_SECONDS = 1800.0
_START_TIMEOUT = 120.0
_PRESTART_ATTEMPTS = 3
_MCP_READY_TIMEOUT = 30.0
_OUTPUT_LIMIT = 4000
# ACP_PROTOCOL: the env vars an agent of that API reads by default, and whether its base URL keeps /v1.
_PROTOCOLS = {
    "openai": ("OPENAI_BASE_URL", "OPENAI_API_KEY", "OPENAI_MODEL", True),
    "anthropic": ("ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", "ANTHROPIC_MODEL", False),
    "gemini": ("GOOGLE_GEMINI_BASE_URL", "GEMINI_API_KEY", "GEMINI_MODEL", False),
}
def per_conversation_home() -> bool:
    """Whether each conversation's agent gets a HOME of its own (a config template, or prestart
    state), in the workspace."""
    return bool(os.environ.get("ACP_CONFIG_TEMPLATE") or os.environ.get("ACP_PRESTART_STATE"))


# The hooks go into each conversation's HOME, not the shim's (arc_shim.wait_intutic_hooks).
arc_shim.HOOKS_LINKED_BY_FAMILY = per_conversation_home()

_PLACEHOLDER = re.compile(r"\{(base_url|api_key|model|mcp_url|cwd|home|port)\}")


def _clip(text: str) -> str:
    return text if len(text) <= _OUTPUT_LIMIT else text[:_OUTPUT_LIMIT] + "…"


def _render(text: str, values: dict[str, str]) -> str:
    return _PLACEHOLDER.sub(lambda m: values[m.group(1)], text)


def _conversation_port(key: str) -> int:
    """A local port of the conversation's own, the same in every process: the agent's config,
    which names it, then reads the same after a restart (OpenClaw journals its config and checks
    it on start). The next free one when another conversation has it."""
    first = 20000 + int(key, 16) % 20000
    for port in list(range(first, 40000)) + list(range(20000, first)):
        with socket.socket() as s:
            try:
                s.bind(("127.0.0.1", port))
            except OSError:
                continue
            return port
    raise RuntimeError("no free local port for the conversation")


def _wait_ready(port: int, ready_urls: list[str], proc: subprocess.Popen, timeout: float, output) -> None:
    """Waits until the prestart server answers every one of ready_urls with 200 at once, or, with
    none, listens on port. output() is the server's last lines, for the error when it exits."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            time.sleep(0.2)  # the relay reads what it printed last
            raise RuntimeError(f"ACP_PRESTART exited ({proc.returncode}) before it was ready; its last output:\n" + output())
        try:
            if not ready_urls:
                socket.create_connection(("127.0.0.1", port), timeout=1).close()
                return
            if all(_answers_ok(url) for url in ready_urls):
                return
        except OSError:  # not up yet
            pass
        time.sleep(0.25)
    raise RuntimeError(f"ACP_PRESTART was not ready ({' '.join(ready_urls) or f'listening on {port}'}) within {timeout:g}s")


def _answers_ok(url: str) -> bool:
    try:
        with urllib.request.urlopen(url, timeout=2) as resp:
            return resp.status == 200
    except OSError:  # urllib's errors (a 503 too) are OSErrors
        return False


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
        # The conversation's turns, for an agent whose state was moved aside (ACP_PRESTART_STATE):
        # its first prompt then carries the conversation so far.
        self.transcript = arc_shim.Transcript(self.cwd / ".arc" / f"acp-transcript-{arc_shim.state_key(session_id)}.jsonl")
        self.state_reset = False
        self.events: "queue.Queue[dict]" = queue.Queue()
        self.turn_lock = threading.Lock()
        self.last_used = time.monotonic()
        self.loading = False
        self.instructed = False
        protocol = os.environ.get("ACP_PROTOCOL", "openai")
        if protocol not in _PROTOCOLS:
            raise RuntimeError(f"ACP_PROTOCOL={protocol}: not one of {', '.join(_PROTOCOLS)}")
        url_env, key_env, model_env, keeps_v1 = _PROTOCOLS[protocol]
        base_url = arc_shim.session_model_url(rt, session_id)
        if not keeps_v1 and base_url.endswith("/v1"):
            base_url = base_url[: -len("/v1")]
        self.mcp_mode = os.environ.get("ACP_MCP", "session")
        if self.mcp_mode not in ("session", "config"):
            raise RuntimeError(f"ACP_MCP={self.mcp_mode}: not session or config")
        env = arc_shim.turn_env()  # the starting turn's own variables too
        env[os.environ.get("ACP_BASE_URL_ENV", url_env)] = base_url
        env[os.environ.get("ACP_API_KEY_ENV", key_env)] = rt.api_key
        if rt.model_name:
            env[os.environ.get("ACP_MODEL_ENV", model_env)] = rt.model_name
        template, prestart = os.environ.get("ACP_CONFIG_TEMPLATE", ""), os.environ.get("ACP_PRESTART", "")
        home = pathlib.Path(env.get("HOME") or pathlib.Path.home())
        if per_conversation_home():
            home = self.cwd / ".arc" / f"home-{arc_shim.state_key(session_id)}"
            home.mkdir(parents=True, exist_ok=True)
            env["HOME"] = str(home)
        values = {"base_url": base_url, "api_key": rt.api_key, "model": rt.model_name or "",
                  "mcp_url": arc_shim.local_mcp_url(rt, always=self.mcp_mode == "config"), "cwd": str(self.cwd), "home": str(home),
                  "port": str(_conversation_port(arc_shim.state_key(f"{context_id}\x00{session_id}")))}
        if template:
            self._write_config(template, home, values)
        if per_conversation_home():
            arc_shim.link_intutic_hooks(home)  # the CLI's HOME is this conversation's: its hooks too
        # Counted before the agent (or its prestart server) can connect to the bound tools.
        self.listed_before = arc_shim.local_mcp_listings()
        self.prestart = None
        self.prestart_tail: collections.deque[str] = collections.deque(maxlen=20)
        try:
            if prestart:
                self._start_prestart(prestart, values, env)
            command = os.environ.get("ACP_COMMAND", "")
            if not command:
                raise RuntimeError("ACP_COMMAND is not set: the HarnessClass names the agent's command line")
            self.peer = arc_stdio.Peer([_render(w, values) for w in shlex.split(command)], env=env, cwd=self.cwd,
                                       on_notification=self._notified, on_request=self._requested,
                                       on_stderr=lambda line: log(f"acp: {line}"))
            init = self.peer.call("initialize", {"protocolVersion": PROTOCOL_VERSION,
                                                 "clientCapabilities": {"fs": {"readTextFile": False, "writeTextFile": False}, "terminal": False}},
                                  timeout=_START_TIMEOUT)
            self.capabilities = init.get("agentCapabilities") or {}
            self.auth_methods = [m.get("id") for m in init.get("authMethods") or [] if isinstance(m, dict)]
            self._write_instructions()
            self.acp_session = self._open_session()
        except BaseException:
            self.close()
            raise

    def _start_prestart(self, prestart: str, values: dict[str, str], env: dict) -> None:
        """Starts the prestart server and waits until it is ready. One that exits first is started
        again, up to _PRESTART_ATTEMPTS times, as a supervisor would: OpenClaw's Gateway has been
        seen to exit (status 1, nothing printed) on its first start after a restart, on CI only.
        After the last attempt its state (ACP_PRESTART_STATE) is moved aside, and it starts once
        more on fresh state."""
        ready = [_render(u, values) for u in os.environ.get("ACP_PRESTART_READY", "").split()]
        attempt, reset = 0, False
        while True:
            attempt += 1
            self.prestart_tail.clear()
            self.prestart = arc_shim.popen_lasting([_render(w, values) for w in shlex.split(prestart)], env=env, cwd=self.cwd,
                                                   stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                                   text=True, start_new_session=True)
            threading.Thread(target=self._relay_prestart, args=(self.prestart,), daemon=True, name="acp-prestart").start()
            try:
                _wait_ready(int(values["port"]), ready, self.prestart, _START_TIMEOUT, lambda: "\n".join(self.prestart_tail))
                return
            except RuntimeError as e:
                if self.prestart.poll() is None:
                    raise  # not ready in time
                if attempt < _PRESTART_ATTEMPTS:
                    self.log(f"acp: prestart attempt {attempt} of {_PRESTART_ATTEMPTS} failed, starting it again: {e}")
                    time.sleep(2 * attempt)
                elif reset or not self._move_state_aside(values, e):
                    raise
                else:
                    reset = True

    def _move_state_aside(self, values: dict[str, str], cause: Exception) -> bool:
        """Moves the prestart server's state (ACP_PRESTART_STATE, under the agent's HOME) aside, to
        <path>.unstartable-<UTC time>, after it would not start on it: the conversation goes on, on
        fresh state, carried in its transcript. Nothing is deleted. False with no state named."""
        name = os.environ.get("ACP_PRESTART_STATE", "")
        if not name.startswith("~/"):
            return False
        state = (pathlib.Path(values["home"]) / name[2:]).resolve()
        if not state.is_relative_to(self.cwd.resolve()) or not state.exists():
            return False  # only ever the conversation's own
        aside = state.with_name(f"{state.name}.unstartable-{time.strftime('%Y%m%dT%H%M%SZ', time.gmtime())}")
        state.rename(aside)
        template = os.environ.get("ACP_CONFIG_TEMPLATE", "")
        if template:
            self._write_config(template, pathlib.Path(values["home"]), values)  # it may have lived in the state
        self.log(f"acp: the prestart server would not start on {state} ({str(cause).splitlines()[0]}); "
                 f"moved it to {aside.name} and starting on fresh state, the conversation so far in its next prompt")
        self.state_reset = True
        self.session_file.unlink(missing_ok=True)  # the agent's session went with the state
        return True

    def _relay_prestart(self, proc: subprocess.Popen) -> None:
        """The prestart server's output, in the harness's log, its last lines kept for the error
        when it exits before it is ready."""
        for line in proc.stdout:
            line = line.rstrip()[:400]
            self.prestart_tail.append(line)
            self.log(f"prestart: {line}")

    @property
    def alive(self) -> bool:
        return self.peer.alive and (self.prestart is None or self.prestart.poll() is None)

    def close(self) -> None:
        if getattr(self, "peer", None) is not None:
            self.peer.close()
        if self.prestart is not None:
            arc_shim._stop_process(self.prestart)

    def _write_config(self, template: str, home: pathlib.Path, values: dict[str, str]) -> None:
        dest = os.environ.get("ACP_CONFIG_PATH", "")
        if not dest or os.path.isabs(dest):
            raise RuntimeError(f"ACP_CONFIG_PATH={dest!r}: name ~/... or a path in the working directory")
        path = home / dest[2:] if dest.startswith("~/") else self.cwd / dest
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(_render(pathlib.Path(template).read_text(), values))
        if dest.startswith("~/"):
            # The rendered config replaced the one the gates' hooks were merged into.
            arc_shim.link_intutic_hooks(home, only=dest[2:])

    def _write_instructions(self) -> None:
        name = os.environ.get("ACP_SYSTEM_FILE", "")
        if name and self.rt.system_message:
            (self.cwd / name).write_text(self.rt.system_message + "\n")
            self.instructed = True

    def _mcp_servers(self) -> list[dict]:
        url = arc_shim.local_mcp_url(self.rt)
        if not url or self.mcp_mode == "config":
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
        if self.rt.tools and self.mcp_mode == "session":
            # The agent connects session/new's MCP servers in the background; its model is offered
            # no bound tool until it has listed them, so the first prompt waits for that (bounded).
            # One configured from its file lists them when it needs them (OpenClaw: at a prompt).
            if not arc_shim.wait_local_mcp_listed(self.listed_before, _MCP_READY_TIMEOUT):
                self.log(f"acp: the agent had not listed its bound tools within {_MCP_READY_TIMEOUT:g}s; prompting without waiting further")
        return session

    def _session(self) -> str:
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
        self.log(f"acp: refusing the agent's {method} request (not a client method this harness serves)")
        raise arc_stdio.RequestError(-32601, f"the harness does not answer {method}")

    def turn(self, prompt: str) -> Iterator[arc_shim.TaskEvent]:
        with self.turn_lock:
            self.last_used = time.monotonic()
            while not self.events.empty():
                self.events.get_nowait()
            said = prompt
            if self.state_reset:
                prompt = self.transcript.preface(prompt)
                self.state_reset = False
            if not self.instructed and self.rt.system_message:
                prompt = f"{self.rt.system_message}\n\n{prompt}"
                self.instructed = True
            outcome: dict = {}
            answer: list[str] = []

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
                for ev in self._follow():
                    if ev.kind == "text":
                        answer.append(ev.text)
                    yield ev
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
            self.transcript.append(said, "".join(answer))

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
    name = os.environ.get("ACP_HARNESS_NAME") or "harness-" + os.path.basename((shlex.split(os.environ.get("ACP_COMMAND", "")) or ["acp"])[0])
    description = "An Agent Client Protocol agent, one session per contextId, model via the platform."
    version = "0.1.0"
    skills = [{"id": "code", "name": "code", "description": "Agentic coding in the workspace", "tags": ["code", "acp"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self._conversations = arc_shim.Conversations(
            lambda context_id, session_id: _Conversation(self.rt, context_id, session_id, self._log), IDLE_SECONDS, "acp",
            max_live=int(os.environ.get("ACP_MAX_LIVE") or 0))

    def _log(self, msg: str) -> None:
        print(f"{self.name}: {msg}", flush=True)

    def reply_stream(self, prompt, history, session_id, context_id):
        yield from self._conversations.get(context_id, session_id).turn(prompt)
