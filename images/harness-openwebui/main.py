#!/usr/bin/env python3
"""harness-openwebui: Open WebUI on arc-shim, its chat pipeline driven over its API.

Open WebUI runs on localhost (`open-webui serve`), its state in the workspace (DATA_DIR), its
login off (one built-in user on localhost, whose token the adapter signs in for), and offline:
no model or embedding downloads, no telemetry. Its one OpenAI connection is the shim's session
model proxy under one name, which each turn moves to its own session (the session header Open
WebUI cannot add itself), so turns run one at a time; the key is the platform's placeholder, the
guardian holding the real one. The bound tools are the shim's localhost MCP server, registered as
an MCP tool server and offered to the model by native function calling.

A turn is one POST /api/chat/completions, streamed, with the conversation's history: the answer's
text arrives as the turn's text. A cancel closes the stream, which stops Open WebUI's run of it.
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

import arc_shim

WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
PORT = int(os.environ.get("ARC_OPENWEBUI_PORT", "8090"))
BASE = f"http://127.0.0.1:{PORT}"
READY_SECONDS = 300.0
MODEL_KEY = "openwebui"  # the session model proxy's name for Open WebUI's one OpenAI connection
TOOL_SERVER = "agentidp"


def tool_servers(mcp_url: str) -> list:
    """Open WebUI's tool server connections: the shim's MCP server, when the agent has tools."""
    if not mcp_url:
        return []
    return [{"type": "mcp", "url": mcp_url, "path": "", "auth_type": "none", "key": "",
             "config": {"enable": True, "access_control": None},
             "info": {"id": TOOL_SERVER, "name": "Agent-IDP tools", "description": "The tools the platform binds to this agent."}}]


def completion_body(model: str, history: list, prompt: str, system: str, tools: bool) -> dict:
    """A streamed chat completion of prompt after history, the tools offered natively."""
    messages = ([{"role": "system", "content": system}] if system else []) + [
        {"role": "user" if h.get("role") == "user" else "assistant", "content": h.get("content", "")} for h in history]
    messages.append({"role": "user", "content": prompt})
    body = {"model": model, "messages": messages, "stream": True, "params": {"function_calling": "native"}}
    if tools:
        body["tool_ids"] = [f"server:mcp:{TOOL_SERVER}"]
    return body


def deltas(lines):
    """The content deltas of an OpenAI-format event stream, as they arrive. An error in the
    stream fails the turn."""
    for raw in lines:
        line = raw.decode("utf-8", "replace").strip() if isinstance(raw, bytes) else raw.strip()
        if not line.startswith("data:"):
            continue
        data = line[5:].strip()
        if data == "[DONE]":
            break
        try:
            chunk = json.loads(data)
        except ValueError:
            continue
        if not isinstance(chunk, dict):
            continue
        if chunk.get("error"):
            err = chunk["error"]
            raise RuntimeError(f"Open WebUI: {err.get('message') if isinstance(err, dict) else err}")
        for choice in chunk.get("choices") or []:
            delta = (choice.get("delta") or {}).get("content")
            if delta:
                yield delta


def message_text(body) -> str:
    """The answer of a completion Open WebUI did not stream: one OpenAI-format JSON body. An error
    body fails the turn."""
    if isinstance(body, dict):
        if body.get("error") or body.get("detail"):
            err = body.get("error") or body.get("detail")
            raise RuntimeError(f"Open WebUI: {err.get('message') if isinstance(err, dict) else err}")
        for choice in body.get("choices") or []:
            content = (choice.get("message") or {}).get("content")
            if isinstance(content, str):
                return content
    raise RuntimeError(f"Open WebUI answered no completion: {json.dumps(body)[:300]}")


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
            body = completion_body(self.rt.model_name, history, prompt, self.rt.system_message, bool(arc_shim.local_mcp_url(self.rt)))
            req = urllib.request.Request(f"{BASE}/api/chat/completions", json.dumps(body).encode(),
                                         {"Content-Type": "application/json", "Accept": "text/event-stream",
                                          "Authorization": f"Bearer {self.token}"}, method="POST")
            task = arc_shim.current_task()
            try:
                resp = urllib.request.urlopen(req)  # no deadline: the turn's timeout and its cancel end it
            except urllib.error.HTTPError as e:
                raise RuntimeError(f"Open WebUI answered {e.code}: {e.read().decode(errors='replace')[:400]}") from None
            # A cancel closes the stream: Open WebUI stops its run of the completion.
            remove = task.on_cancel(resp.close) if task is not None else (lambda: None)
            ctype = resp.headers.get("Content-Type", "")
            first: list = []  # the stream's first lines, to say what came back when no text did

            def lines():
                for raw in resp:
                    if len(first) < 5:
                        first.append(raw[:200])
                    yield raw
            texted = False
            try:
                with resp:
                    if "json" in ctype and "event-stream" not in ctype:
                        # Open WebUI ran the completion without streaming it: one body.
                        text = message_text(json.loads(resp.read() or b"{}"))
                        texted = bool(text)
                        yield arc_shim.TaskEvent("text", text)
                    else:
                        for delta in deltas(lines()):
                            texted = True
                            yield arc_shim.TaskEvent("text", delta)
            except (OSError, ValueError, AttributeError):
                if task is not None and task.cancel_requested:
                    raise arc_shim.Canceled("the turn was cancelled") from None
                raise
            finally:
                remove()
            if task is not None and task.cancel_requested:
                raise arc_shim.Canceled("the turn was cancelled")
            if not texted:
                self._log(f"the completion carried no text ({ctype}): {first}")


if __name__ == "__main__":
    arc_shim.serve(OpenWebUIAdapter, "You are a helpful assistant running in Open WebUI. Answer concisely.")
