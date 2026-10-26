#!/usr/bin/env python3
"""harness-n8n: n8n on arc-shim, an n8n AI Agent workflow driven through its chat webhook.

The image carries one workflow (workflow.json): a Chat Trigger, an AI Agent on an OpenAI Chat
Model, a window memory keyed by the chat's session, and an MCP Client tool, which is left out when
the agent has no tools (n8n fails a run whose MCP server lists none). At start the workflow
and its model credential are imported into n8n's state in the workspace (N8N_USER_FOLDER, its
encryption key kept beside it) and n8n serves them on localhost. The credential's URL is the
shim's session model proxy under one name, which each turn moves to its own session (the session
header n8n cannot add itself), so turns run one at a time; the key is the platform's placeholder,
the guardian holding the real one. The bound tools are the shim's localhost MCP server, which
answers n8n's MCP client in the protocol revision it asks for. When a task's tools give or take
away the agent's only ones, n8n is started again with the workflow that fits.

A turn is one chat message (sessionId: the conversation), its answer the workflow's output. A
cancel stops n8n, and its run with it; the next turn starts it again. n8n's telemetry and version
checks are off: the sandbox has no route out.
"""

import collections
import json
import os
import pathlib
import secrets
import subprocess
import threading
import time
import urllib.error
import urllib.request

import arc_shim

WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
WORKFLOW = pathlib.Path(os.environ.get("ARC_N8N_WORKFLOW", "/app/workflow.json"))
PORT = int(os.environ.get("ARC_N8N_PORT", "5678"))
READY_SECONDS = 180.0
WEBHOOK = f"http://127.0.0.1:{PORT}/webhook/agentidp/chat"
MODEL_KEY = "n8n"  # the session model proxy's name for the credential's URL
CREDENTIAL_ID = "agentidpmodel01"
WORKFLOW_ID = "agentidpchat0001"


def credential(model_url: str, api_key: str) -> list:
    """The workflow's model credential: OpenAI-compatible, at model_url."""
    return [{"id": CREDENTIAL_ID, "name": "agentidp", "type": "openAiApi", "data": {"apiKey": api_key, "url": model_url}}]


def workflow(with_tools: bool) -> list:
    """The image's workflow, its MCP Client tool left out when there are no tools to list."""
    flows = json.loads(WORKFLOW.read_text())
    if not with_tools:
        for wf in flows:
            dropped = {n["name"] for n in wf["nodes"] if n["type"].endswith(".mcpClientTool")}
            wf["nodes"] = [n for n in wf["nodes"] if n["name"] not in dropped]
            wf["connections"] = {k: v for k, v in wf["connections"].items() if k not in dropped}
    return flows


def chat_body(text: str, session: str, action: str = "sendMessage") -> dict:
    return {"action": action, "sessionId": session, "chatInput": text}


def answer_of(reply: dict) -> str:
    """The workflow's answer: its last node's output."""
    if not isinstance(reply, dict):
        return str(reply)
    if "output" in reply:
        return str(reply["output"])
    if reply.get("message") == "Error in workflow":
        raise RuntimeError("n8n: the workflow failed")
    return json.dumps(reply)


class N8nAdapter(arc_shim.Adapter):
    name = "harness-n8n"
    description = "An n8n AI Agent workflow (chat trigger, OpenAI chat model, memory, MCP tools), model via the platform."
    version = "0.1.0"
    skills = [{"id": "chat", "name": "chat", "description": "n8n AI Agent workflow", "tags": ["chat", "n8n"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self.state = WORKSPACE / ".arc" / "n8n"
        self.proc = None
        self.lock = threading.Lock()  # one turn at a time: the credential's URL names one session
        self.errors = collections.deque(maxlen=8)  # n8n's error lines: its webhook answers a failed run without them
        self.with_tools = None  # whether the running n8n's workflow has the MCP client
        self.tools_seen = -1  # arc_shim.tools_generation() when that was decided

    def _log(self, msg: str) -> None:
        print(f"{self.name}: {msg}", flush=True)

    def _env(self) -> dict:
        self.state.mkdir(parents=True, exist_ok=True)
        key_file = self.state / "encryption-key"
        if not key_file.exists():
            key_file.write_text(secrets.token_hex(24))
            key_file.chmod(0o600)
        env = dict(os.environ)
        env.update({
            "N8N_USER_FOLDER": str(self.state), "N8N_ENCRYPTION_KEY": key_file.read_text().strip(),
            "N8N_PORT": str(PORT), "N8N_LISTEN_ADDRESS": "127.0.0.1",
            "N8N_DIAGNOSTICS_ENABLED": "false", "N8N_VERSION_NOTIFICATIONS_ENABLED": "false",
            "N8N_PERSONALIZATION_ENABLED": "false", "N8N_TEMPLATES_ENABLED": "false",
            # Its MCP server registry is fetched from the internet at start, which times out here.
            "N8N_DISABLED_MODULES": "mcp-registry",
            # The workflow reads the platform's model name, system message and tools from the environment.
            "N8N_BLOCK_ENV_ACCESS_IN_NODE": "false",
            "AGENTIDP_SYSTEM_MESSAGE": self.rt.system_message, "AGENTIDP_MODEL_NAME": self.rt.model_name,
            "ARC_N8N_MCP_URL": arc_shim.local_mcp_url(self.rt, always=True),
        })
        return env

    def _start(self) -> None:
        """Imports the workflow and its credential, publishes it, and starts n8n; waits until the
        chat webhook answers."""
        env = self._env()
        self.tools_seen = arc_shim.tools_generation()
        self.with_tools = bool(arc_shim.bound_tools(self.rt))
        flow = self.state / "workflow.json"
        flow.write_text(json.dumps(workflow(self.with_tools)))
        cred = self.state / "credential.json"
        cred.write_text(json.dumps(credential(arc_shim.session_model_url(self.rt, "", key=MODEL_KEY), self.rt.api_key)))
        cred.chmod(0o600)
        for args in (["n8n", "import:credentials", f"--input={cred}"], ["n8n", "import:workflow", f"--input={flow}"],
                     ["n8n", "publish:workflow", f"--id={WORKFLOW_ID}"]):
            done = subprocess.run(args, env=env, capture_output=True, text=True, timeout=300)
            if done.returncode != 0:
                raise RuntimeError(f"{' '.join(args[:2])} exited {done.returncode}: {(done.stderr or done.stdout)[-400:]}")
        self.proc = arc_shim.popen_lasting(["n8n", "start"], env=env, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                           stderr=subprocess.STDOUT, start_new_session=True)
        threading.Thread(target=self._relay, args=(self.proc,), daemon=True, name="n8n-log").start()
        deadline = time.monotonic() + READY_SECONDS
        while True:
            if self.proc.poll() is not None:
                raise RuntimeError(f"n8n exited with status {self.proc.returncode} before it was ready")
            try:
                # The chat trigger answers loadPreviousSession without running the agent: its webhook is live.
                self._post(chat_body("", "readiness", "loadPreviousSession"), timeout=5)
                return
            except (urllib.error.URLError, OSError, ValueError):
                if time.monotonic() > deadline:
                    raise RuntimeError(f"n8n's chat webhook was not ready within {READY_SECONDS:.0f}s") from None
                time.sleep(1)

    def _relay(self, proc) -> None:
        for raw in proc.stdout:
            line = raw.decode("utf-8", "replace").rstrip()
            if line and not line.startswith(" - "):
                self._log(f"n8n: {line}"[:400])
                if line.startswith("Error"):
                    self.errors.append(line[:200])

    def _post(self, body: dict, timeout=None) -> dict:
        req = urllib.request.Request(WEBHOOK, json.dumps(body).encode(), {"Content-Type": "application/json"}, method="POST")
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            return json.loads(resp.read() or b"{}")

    def _stop(self) -> None:
        if self.proc is not None:
            arc_shim._stop_process(self.proc)
            self.proc = None

    def reply(self, prompt, history, session_id, context_id):
        with self.lock:
            if self.proc is not None and arc_shim.tools_generation() != self.tools_seen:
                # A task added tools: n8n starts again only when the MCP client must come or go.
                self.tools_seen = arc_shim.tools_generation()
                if bool(arc_shim.bound_tools(self.rt)) != self.with_tools:
                    self._stop()
            if self.proc is None or self.proc.poll() is not None:
                self._start()
            self.errors.clear()
            arc_shim.session_model_url(self.rt, session_id, key=MODEL_KEY)  # this turn's calls carry its session
            task = arc_shim.current_task()
            remove = task.on_cancel(self._stop) if task is not None else (lambda: None)
            try:
                reply = self._post(chat_body(prompt, arc_shim.state_key(f"{context_id}\x00{session_id}")))
            except (urllib.error.URLError, OSError) as e:
                if task is not None and task.cancel_requested:
                    raise arc_shim.Canceled("the turn was cancelled: n8n was stopped") from None
                if isinstance(e, urllib.error.HTTPError):
                    reply = json.loads(e.read() or b"{}")
                else:
                    raise RuntimeError(f"n8n is unreachable: {e}") from None
            finally:
                remove()
            try:
                return answer_of(reply)
            except RuntimeError as failed:
                time.sleep(0.2)  # its log line can trail the webhook's answer
                raise RuntimeError(f"{failed}: {'; '.join(self.errors) or 'n8n logged no error'}") from None


if __name__ == "__main__":
    arc_shim.serve(N8nAdapter, "You are a helpful assistant built with n8n. Answer concisely.")
