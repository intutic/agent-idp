#!/usr/bin/env python3
"""harness-goose: the Goose catalog harness on arc-shim.

Each turn runs Goose's own CLI (`goose run`) headlessly in a per-contextId working directory
under /workspace, naming the Goose session after the contextId and resuming it on later turns
so the conversation continues in Goose's own store. The model is Goose's openai provider
pointed at AGENTIDP_MODEL_BASE_URL (host + base path), so the sandbox's guardian still fronts
every model call, with the inbound X-AgentIDP-Session header on each (OPENAI_CUSTOM_HEADERS); the
keyring and telemetry are off, as a container needs. Bound tools reach Goose as one streamable
HTTP extension, the shim's localhost MCP server over every binding (MCP and UTCP, narrowed to
TOOL_<NAME>_TOOLS, tokens presented as the contract says).
"""

import json
import os
import pathlib
import threading
from urllib.parse import urlsplit

import arc_shim

SYSTEM_MESSAGE = "You are Goose, a software engineering agent. Work in the current directory and answer briefly."
WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))


class GooseAdapter(arc_shim.Adapter):
    name = "harness-goose"
    description = "Goose CLI (headless `goose run`, developer extension) over an OpenAI-compatible model; one resumed session per contextId."
    version = "0.2.0"
    skills = [{"id": "code", "name": "code", "description": "Agentic coding in the workspace", "tags": ["code", "goose"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self._started = set()
        self._lock = threading.Lock()
        u = urlsplit(rt.model_base_url)
        self._host = f"{u.scheme}://{u.netloc}"
        self._base_path = u.path.strip("/") + "/chat/completions"

    def reply(self, prompt, history, session_id, context_id):
        key = context_id or "stateless"
        cwd = WORKSPACE / key
        cwd.mkdir(parents=True, exist_ok=True)
        env = dict(os.environ)
        env.update({
            "GOOSE_PROVIDER": "openai", "GOOSE_MODEL": self.rt.model_name,
            "OPENAI_HOST": self._host, "OPENAI_BASE_PATH": self._base_path, "OPENAI_API_KEY": self.rt.api_key,
            "GOOSE_DISABLE_KEYRING": "1", "GOOSE_TELEMETRY_ENABLED": "false", "GOOSE_MODE": "auto",
            # Goose's own model-call limits (seconds): the turn's timeout, not Goose's default.
            "OPENAI_TIMEOUT": str(int(arc_shim.model_timeout())), "GOOSE_STREAM_TIMEOUT": str(int(arc_shim.model_timeout())),
        })
        headers = self.rt.model_headers(session_id)
        if headers:
            env["OPENAI_CUSTOM_HEADERS"] = ",".join(f"{k}={v}" for k, v in headers.items())
        args = ["goose", "run", "-t", prompt, "--system", self.rt.system_message, "--with-builtin", "developer",
                "--max-turns", "50", "-q", "--output-format", "json"]
        tools_url = arc_shim.local_mcp_url(self.rt)
        if tools_url:
            args += ["--with-streamable-http-extension", tools_url]
        if context_id:
            args += ["-n", key]
            with self._lock:
                if key in self._started:
                    args.append("--resume")
        else:
            args.append("--no-session")
        proc = arc_shim.run_cli(args, cwd=cwd, env=env)
        if proc.returncode != 0:
            raise RuntimeError(f"goose exited {proc.returncode}: {(proc.stderr or proc.stdout).strip()[-600:]}")
        if context_id:
            with self._lock:
                self._started.add(key)
        return _result_text(proc.stdout)


def _result_text(stdout):
    """Pull the final assistant text out of `goose run --output-format json`; fall back to the raw text."""
    stdout = stdout.strip()
    try:
        doc = json.loads(stdout)
    except ValueError:
        return stdout or "(no reply)"
    for key in ("result", "response", "output", "text"):
        v = doc.get(key) if isinstance(doc, dict) else None
        if isinstance(v, str) and v.strip():
            return v.strip()
    msgs = doc.get("messages") if isinstance(doc, dict) else None
    if isinstance(msgs, list):
        for m in reversed(msgs):
            if m.get("role") == "assistant":
                texts = [c.get("text") for c in m.get("content", []) if isinstance(c, dict) and c.get("type") == "text"]
                if any(texts):
                    return "\n".join(t for t in texts if t).strip()
    return json.dumps(doc)


if __name__ == "__main__":
    arc_shim.serve(GooseAdapter, SYSTEM_MESSAGE)
