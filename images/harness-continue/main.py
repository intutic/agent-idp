#!/usr/bin/env python3
"""harness-continue: Continue's CLI (`cn`) on arc-shim, in print mode, one run per turn.

Each turn runs `cn -p --format json --auto --config <file> -- <turn>` in the conversation's working
directory with a HOME of the conversation's own, where Continue keeps its sessions: a later turn
adds --resume, which continues that HOME's last session, the conversation's. The config file
names the platform's model as an OpenAI-compatible model (the session header on its calls, the
key the platform's placeholder: the guardian holds the real one) and the bound tools as one MCP
server, the shim's localhost one; --auto allows every tool (the sandbox contains the agent). The
system message is a rule. Print mode's JSON is the turn's answer only, so the turn has no steps
of its own to stream; a cancel stops the run.
"""

import json
import os
import pathlib

import arc_shim

WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))


def config(rt: arc_shim.Runtime, session_id: str) -> str:
    """Continue's config.yaml (JSON is YAML) for a turn."""
    model = {"name": "platform", "provider": "openai", "model": rt.model_name, "apiBase": rt.model_base_url,
             "apiKey": rt.api_key, "roles": ["chat", "edit", "apply", "summarize"], "capabilities": ["tool_use"]}
    headers = rt.model_headers(session_id) if session_id else {}
    if headers:
        model["requestOptions"] = {"headers": headers}
    doc = {"name": "agentidp", "version": "1.0.0", "schema": "v1", "models": [model]}
    tools = arc_shim.local_mcp_url(rt)
    if tools:
        doc["mcpServers"] = [{"name": "agentidp", "type": "streamable-http", "url": tools}]
    return json.dumps(doc)


def result(stdout: str) -> str:
    """The turn's answer from `cn -p --format json`: its response, when its status is success."""
    try:
        doc = json.loads(stdout.strip().splitlines()[-1])
    except (ValueError, IndexError):
        raise RuntimeError(f"cn answered no JSON: {stdout.strip()[-400:]}") from None
    if not isinstance(doc, dict) or doc.get("status") != "success":
        status = doc.get("status") if isinstance(doc, dict) else "without a status"
        raise RuntimeError(f"cn ended the turn {status}: {stdout.strip()[-400:]}")
    return str(doc.get("response") or "")


class ContinueAdapter(arc_shim.Adapter):
    name = "harness-continue"
    description = "Continue's CLI (cn) in print mode, one resumed session per contextId, model via the platform."
    version = "0.1.0"
    skills = [{"id": "code", "name": "code", "description": "Agentic coding in the workspace", "tags": ["code", "continue"]}]

    def reply(self, prompt, history, session_id, context_id):
        cwd = WORKSPACE / (context_id or "stateless")
        cwd.mkdir(parents=True, exist_ok=True)
        home = cwd / ".arc" / f"home-{arc_shim.state_key(session_id)}"
        home.mkdir(parents=True, exist_ok=True)
        cfg = home / "agentidp-continue.yaml"
        cfg.write_text(config(self.rt, session_id))
        resume = any((home / ".continue" / "sessions").glob("*.json"))
        args = ["cn", "-p", "--format", "json", "--auto", "--config", str(cfg)]
        if resume:
            args.append("--resume")
        if self.rt.system_message:
            args += ["--rule", self.rt.system_message]
        proc = arc_shim.run_cli(args + ["--", prompt], cwd=cwd, env=dict(os.environ, HOME=str(home)))
        if proc.returncode != 0:
            raise RuntimeError(f"cn exited {proc.returncode}: {(proc.stderr or proc.stdout).strip()[-600:]}")
        return result(proc.stdout)


if __name__ == "__main__":
    arc_shim.serve(ContinueAdapter, "You are Continue, a software engineering agent. Work in the current directory and answer briefly.")
