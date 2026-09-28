#!/usr/bin/env python3
"""harness-claudecode: Anthropic's Claude Code CLI as the ClaudeCode catalog harness, on arc-shim.

Each turn runs `claude -p <prompt> --output-format json` in a per-contextId working directory
under /workspace, resuming the CLI's own session for that contextId (`--resume`) so the
conversation continues across turns. The CLI is pointed at the platform's model path through
ANTHROPIC_BASE_URL: LiteLLM serves the Anthropic Messages API for any provider (and mockllm's
/v1/messages does for the checker), so the sandbox's guardian still fronts every model call.
The CLI's non-model traffic (telemetry, updates) is switched off; the sandbox has no route out.

Bound tools reach the CLI as one MCP server, the shim's localhost server over every binding (MCP
and UTCP, narrowed to TOOL_<NAME>_TOOLS, tokens presented as the contract says), passed with
--mcp-config and --strict-mcp-config so it is the only MCP server the CLI loads. The CLI runs with
--dangerously-skip-permissions because nothing answers its permission prompts in -p mode: the
sandbox — gVisor, no capabilities, a NetworkPolicy that reaches only the platform — is what
contains what it does.
"""

import json
import os
import pathlib
import subprocess
import threading

import arc_shim

SYSTEM_MESSAGE = "You are Claude Code running as an Agent-IDP harness. Answer concisely; edit files in the workspace when asked."
WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))


class ClaudeCodeCLIAdapter(arc_shim.Adapter):
    name = "harness-claudecode"
    description = "Claude Code (Anthropic's CLI) in non-interactive mode, one resumed session per contextId, model via the platform."
    version = "0.4.0"
    skills = [{"id": "code", "name": "code", "description": "Agentic coding in the workspace", "tags": ["code", "claude-code"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self._sessions: dict[str, str] = {}
        self._lock = threading.Lock()

    def reply(self, prompt, history, session_id, context_id):
        key = context_id or "stateless"
        cwd = WORKSPACE / key
        cwd.mkdir(parents=True, exist_ok=True)
        base = self.rt.model_base_url
        if base.endswith("/v1"):
            base = base[: -len("/v1")]  # the CLI appends /v1/messages itself
        env = dict(os.environ)
        env.pop("ANTHROPIC_API_KEY", None)
        env.update({
            "ANTHROPIC_BASE_URL": base,
            # ANTHROPIC_AUTH_TOKEN goes out as `Authorization: Bearer`, which the guardian
            # replaces with the platform's LiteLLM key; ANTHROPIC_API_KEY would go out as
            # `x-api-key`, a header the guardian leaves alone and LiteLLM would read first.
            "ANTHROPIC_AUTH_TOKEN": self.rt.api_key,
            "ANTHROPIC_MODEL": self.rt.model_name,
            "ANTHROPIC_SMALL_FAST_MODEL": self.rt.model_name,
            "DISABLE_TELEMETRY": "1", "DISABLE_ERROR_REPORTING": "1", "DISABLE_AUTOUPDATER": "1",
            "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
        })
        for k, v in self.rt.model_headers(session_id).items():
            env["ANTHROPIC_CUSTOM_HEADERS"] = f"{k}: {v}"
        args = ["claude", "-p", prompt, "--output-format", "json", "--dangerously-skip-permissions",
                "--append-system-prompt", self.rt.system_message]
        tools_url = arc_shim.local_mcp_url(self.rt)
        if tools_url:
            args += ["--mcp-config", json.dumps({"mcpServers": {"agentidp": {"type": "http", "url": tools_url}}}),
                     "--strict-mcp-config"]
        with self._lock:
            prior = self._sessions.get(key)
        if prior:
            args += ["--resume", prior]
        proc = subprocess.run(args, cwd=cwd, env=env, capture_output=True, text=True, timeout=600)
        out = _result_document(proc.stdout)
        if proc.returncode != 0:
            # The CLI's stderr is warnings (e.g. `[claude-code:unrecognized_model]` for any model
            # name it does not know, harmless behind LiteLLM); the failure itself is the JSON
            # result's text, so surface that first.
            detail = (out or {}).get("result") or proc.stderr.strip() or proc.stdout.strip()
            raise RuntimeError(f"claude exited {proc.returncode}: {str(detail)[:600]}")
        if out is None:
            raise RuntimeError(f"claude printed no JSON result: {proc.stdout.strip()[:300]}")
        if out.get("session_id") and context_id:
            with self._lock:
                self._sessions[key] = out["session_id"]
        if out.get("is_error"):
            raise RuntimeError(out.get("result") or "claude reported an error")
        return out.get("result") or ""


def _result_document(stdout):
    """The CLI's final `result` document from `--output-format json` output, or None."""
    try:
        out = json.loads(stdout)
    except ValueError:
        return None
    if isinstance(out, list):
        out = next((o for o in reversed(out) if isinstance(o, dict) and o.get("type") == "result"), out[-1] if out else None)
    return out if isinstance(out, dict) else None


if __name__ == "__main__":
    arc_shim.serve(ClaudeCodeCLIAdapter, SYSTEM_MESSAGE)
