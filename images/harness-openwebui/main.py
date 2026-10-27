#!/usr/bin/env python3
"""harness-openwebui: Open WebUI on arc-shim, its chat pipeline driven over its API.

Open WebUI runs on localhost (`open-webui serve`), its state in the workspace (DATA_DIR), its
login off (one built-in user on localhost, whose token the adapter signs in for), and offline:
no model or embedding downloads, no telemetry. Its one OpenAI connection is the shim's session
model proxy under one name, which each turn moves to its own session (the session header Open
WebUI cannot add itself), so turns run one at a time; the key is the platform's placeholder, the
guardian holding the real one. The bound tools are the shim's localhost MCP server, registered as
an MCP tool server and offered to the model by native function calling.

A turn is one POST /api/chat/completions with the conversation's history, as a new chat of its own:
only a run that names its chat and message runs tools (otherwise Open WebUI hands the model's tool
calls back to the caller), and such a run is a background task. The adapter polls the chat for the
message's output, whose text arrives as the turn's text, and its error fails the turn. A cancel
stops the task.
Open WebUI's branding is left as it is (its licence), so the image may be published.
"""

import json
import os
import pathlib
import secrets
import subprocess
import threading
import time
import urllib.error
import urllib.request
import uuid

import arc_shim

WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
PORT = int(os.environ.get("ARC_OPENWEBUI_PORT", "8090"))
BASE = f"http://127.0.0.1:{PORT}"
READY_SECONDS = 300.0
MODEL_KEY = "openwebui"  # the session model proxy's name for Open WebUI's one OpenAI connection
TOOL_SERVER = "agentidp"
POLL_SECONDS = 0.25


def tool_servers(mcp_url: str) -> list:
    """Open WebUI's tool server connections: the shim's MCP server, when the agent has tools."""
    if not mcp_url:
        return []
    return [{"type": "mcp", "url": mcp_url, "path": "", "auth_type": "none", "key": "",
             "config": {"enable": True, "access_control": None},
             "info": {"id": TOOL_SERVER, "name": "Agent-IDP tools", "description": "The tools the platform binds to this agent."}}]


def completion_body(model: str, history: list, prompt: str, system: str, tools: bool, message_id: str) -> dict:
    """A completion of prompt after history, the tools offered natively, run as a new chat whose
    answer is the message message_id."""
    messages = ([{"role": "system", "content": system}] if system else []) + [
        {"role": "user" if h.get("role") == "user" else "assistant", "content": h.get("content", "")} for h in history]
    messages.append({"role": "user", "content": prompt})
    body = {"model": model, "messages": messages, "stream": True, "params": {"function_calling": "native"},
            # A new chat (no parent), its answer message and a session: Open WebUI runs it as a task.
            "parent_id": None, "id": message_id, "session_id": "agentidp",
            "user_message": {"id": str(uuid.uuid4()), "role": "user", "content": prompt}}
    if tools:
        body["tool_ids"] = [f"server:mcp:{TOOL_SERVER}"]
    return body


def output_text(output) -> str:
    """The text of a message's output items: its message items' text parts, as Open WebUI joins them."""
    texts = []
    for item in output if isinstance(output, list) else []:
        if not isinstance(item, dict) or item.get("type") != "message" or not isinstance(item.get("content"), list):
            continue
        text = "".join(str(p["text"]) for p in item["content"] if isinstance(p, dict) and p.get("text") is not None)
        if text and not text.isspace():
            texts.append(text)
    return "\n".join(texts)


def answer(chat: dict, message_id: str) -> tuple:
    """The answer message's text so far in a chat, and whether its run is done. Its error fails the turn."""
    message = (((chat.get("chat") or {}).get("history") or {}).get("messages") or {}).get(message_id) or {}
    err = message.get("error")
    if err:
        raise RuntimeError(f"Open WebUI: {err.get('content') if isinstance(err, dict) else err}")
    return output_text(message.get("output")), bool(message.get("done"))


class OpenWebUIAdapter(arc_shim.Adapter):
    name = "harness-openwebui"
    description = "Open WebUI's chat pipeline, model via the platform, the agent's tools as an MCP tool server."
    version = "0.1.0"
    skills = [{"id": "chat", "name": "chat", "description": "Open WebUI chat with tools", "tags": ["chat", "open-webui"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self.state = WORKSPACE / ".arc" / "open-webui"
        self.proc = None
        self.token = ""
        self.lock = threading.Lock()  # one turn at a time: the connection's URL names one session

    def _log(self, msg: str) -> None:
        print(f"{self.name}: {msg}", flush=True)

    def _env(self) -> dict:
        self.state.mkdir(parents=True, exist_ok=True)
        # Its session-signing key, kept with its state: otherwise Open WebUI writes a generated one
        # beside its working directory (/app, not the harness user's to write) and exits.
        key_file = self.state / "secret-key"
        if not key_file.exists():
            key_file.write_text(secrets.token_hex(32))
            key_file.chmod(0o600)
        env = dict(os.environ)
        env.update({
            "WEBUI_SECRET_KEY": key_file.read_text().strip(), "WEBUI_SECRET_KEY_FILE": str(key_file),
            # Open WebUI copies its static assets (its branding among them) into STATIC_DIR at start.
            "DATA_DIR": str(self.state), "STATIC_DIR": str(self.state / "static"), "PORT": str(PORT), "HOST": "127.0.0.1",
            "WEBUI_AUTH": "False", "ENABLE_SIGNUP": "False",
            "OPENAI_API_BASE_URL": arc_shim.session_model_url(self.rt, "", key=MODEL_KEY),
            "OPENAI_API_KEY": self.rt.api_key, "ENABLE_OLLAMA_API": "False", "ENABLE_OPENAI_API": "True",
            "TOOL_SERVER_CONNECTIONS": json.dumps(tool_servers(arc_shim.local_mcp_url(self.rt))),
            # Nothing to download in a sandbox: no route out.
            "OFFLINE_MODE": "True", "HF_HUB_OFFLINE": "1", "RAG_EMBEDDING_ENGINE": "openai",
            "RAG_EMBEDDING_MODEL_AUTO_UPDATE": "False", "ENABLE_VERSION_UPDATE_CHECK": "False",
            "SCARF_NO_ANALYTICS": "true", "DO_NOT_TRACK": "true", "ANONYMIZED_TELEMETRY": "false",
            "ENABLE_TITLE_GENERATION": "False", "ENABLE_TAGS_GENERATION": "False", "ENABLE_FOLLOW_UP_GENERATION": "False",
        })
        return env

    def _start(self) -> None:
        self.proc = arc_shim.popen_lasting(["open-webui", "serve", "--host", "127.0.0.1", "--port", str(PORT)], env=self._env(), cwd=self.state,
                                           stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                           start_new_session=True)
        threading.Thread(target=self._relay, args=(self.proc,), daemon=True, name="open-webui-log").start()
        deadline = time.monotonic() + READY_SECONDS
        while True:
            if self.proc.poll() is not None:
                raise RuntimeError(f"Open WebUI exited with status {self.proc.returncode} before it was ready")
            try:
                with urllib.request.urlopen(f"{BASE}/health", timeout=5) as resp:
                    if resp.status == 200:
                        break
            except (urllib.error.URLError, OSError):
                pass
            if time.monotonic() > deadline:
                raise RuntimeError(f"Open WebUI was not ready within {READY_SECONDS:.0f}s")
            time.sleep(1)
        # Login is off: the built-in user's token.
        self.token = self._call("POST", "/api/v1/auths/signin", {"email": "", "password": ""})["token"]

    def _relay(self, proc) -> None:
        for raw in proc.stdout:
            self._log(f"open-webui: {raw.decode('utf-8', 'replace').rstrip()}"[:400])

    def _call(self, method: str, path: str, body=None, timeout: float = 30.0) -> dict:
        headers = {"Content-Type": "application/json"}
        if self.token:
            headers["Authorization"] = f"Bearer {self.token}"
        req = urllib.request.Request(BASE + path, json.dumps(body).encode() if body is not None else None, headers, method=method)
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            return json.loads(resp.read() or b"{}")

    def _stop(self) -> None:
        if self.proc is not None:
            arc_shim._stop_process(self.proc)
            self.proc = None

    def reply_stream(self, prompt, history, session_id, context_id):
        with self.lock:
            if self.proc is None or self.proc.poll() is not None:
                self._start()
            arc_shim.session_model_url(self.rt, session_id, key=MODEL_KEY)  # this turn's calls carry its session
            message_id = str(uuid.uuid4())
            body = completion_body(self.rt.model_name, history, prompt, self.rt.system_message,
                                   bool(arc_shim.local_mcp_url(self.rt)), message_id)
            try:
                run = self._call("POST", "/api/chat/completions", body)
            except urllib.error.HTTPError as e:
                raise RuntimeError(f"Open WebUI answered {e.code}: {e.read().decode(errors='replace')[:400]}") from None
            chat_id, task_ids = run.get("chat_id"), run.get("task_ids") or []
            if not chat_id or not task_ids:
                raise RuntimeError(f"Open WebUI started no run: {json.dumps(run)[:300]}")
            task = arc_shim.current_task()
            sent, done = "", False
            try:
                while not done:
                    if task is not None and task.cancel_requested:
                        raise arc_shim.Canceled("the turn was cancelled")
                    text, done = answer(self._call("GET", f"/api/v1/chats/{chat_id}"), message_id)
                    if not done and not self._call("GET", f"/api/tasks/chat/{chat_id}").get("task_ids"):
                        # The run ended: its last save is the answer, or it ended without one.
                        text, done = answer(self._call("GET", f"/api/v1/chats/{chat_id}"), message_id)
                        if not done:
                            raise RuntimeError("Open WebUI's run ended without an answer")
                    if text.startswith(sent) and len(text) > len(sent):
                        yield arc_shim.TaskEvent("text", text[len(sent):])
                        sent = text
                    if not done:
                        time.sleep(POLL_SECONDS)
            finally:
                if not done:  # cancelled, timed out or failed: stop Open WebUI's run of it
                    for task_id in task_ids:
                        try:
                            self._call("POST", f"/api/tasks/stop/{task_id}")
                        except (urllib.error.URLError, OSError, ValueError):
                            pass
            if not sent:
                self._log(f"the run of chat {chat_id} carried no text")


if __name__ == "__main__":
    arc_shim.serve(OpenWebUIAdapter, "You are a helpful assistant running in Open WebUI. Answer concisely.")
