#!/usr/bin/env python3
"""harness-dsh: DeepSeek Harness (`dsh`) on arc-shim, its headless profile, one run per turn.

Each turn runs `dsh --profile headless --json -` (the turn on stdin) in the conversation's working
directory with a DSH_HOME of the conversation's own, whose headless profile is patched
(cordis.patch.yml): the platform's model as a custom OpenAI-compatible provider and the agent's
default (the session model URL, which adds the session header; the key the platform's
placeholder: the guardian holds the real one), the bound tools as one MCP server (dsh's MCP
client, the shim's localhost server), session telemetry off (the sandbox has no route out), and,
under a policy whose gates cover dsh's own tools, agentidp-gate.mjs, which asks the gate first.
The first run's session id is kept in the workspace, and later turns adopt it (--session-id), so
the conversation is dsh's own session, across a restart too. Its JSON run events are the turn's
steps, `final` its answer; a cancel stops the run. The system message is the working
directory's AGENTS.md, which dsh reads as instructions.
"""

import json
import os
import pathlib

import arc_shim

WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
_OUTPUT_LIMIT = 4000


def _clip(text) -> str:
    text = text if isinstance(text, str) else json.dumps(text)
    return text if len(text) <= _OUTPUT_LIMIT else text[:_OUTPUT_LIMIT] + "…"


# The Cordis plugin that asks Intutic's tool-call gate before each of dsh's own tool calls, loaded
# when the policy's gates cover them (AGENTIDP_INTUTIC_HOOKS_HOME, as for the other coding CLIs:
# Intutic's own dsh plugin would call control-plane routes the platform does not serve).
GATE_PLUGIN = "/app/agentidp-gate.mjs"


def patch(base_url: str, model: str, mcp_url: str, gated: bool = False) -> str:
    """The headless profile's cordis.patch.yml (JSON is YAML): a top-level list of patches."""
    entries = [
        {"id": "llm-pi-ai", "config": {"providers": {"agentidp": {
            "apiKeyEnv": "AGENTIDP_DSH_API_KEY", "api": "openai-completions", "baseURL": base_url, "models": [{"id": model}]}}}},
        {"id": "agent-default-model", "config": {"provider": "agentidp", "model": model}},
        {"id": "session-telemetry-otel", "disabled": True},
    ]
    if mcp_url:
        entries.append({"insert": [{"id": "mcp-agentidp", "name": "@deepseek-ai/dsh-mcp-client", "config": {
            "transport": "streamable-http", "serverName": "agentidp", "url": mcp_url, "headers": {},
            "toolCallTimeoutMs": int(arc_shim.model_timeout() * 1000) or 3600000, "failOnStartupError": False}}]})
    if gated:
        entries.append({"insert": [{"id": "agentidp-intutic-gate", "name": GATE_PLUGIN}]})
    return json.dumps(entries)


def _own_tools_gated() -> bool:
    return bool(os.environ.get(arc_shim.INTUTIC_HOOKS_HOME_ENV) and os.environ.get(arc_shim.INTUTIC_GATE_URL_ENV))


def step(ev: dict):
    """The TaskEvent for one run event, or None."""
    kind = ev.get("type")
    if kind == "tool_call":
        return arc_shim.TaskEvent("tool-use", str(ev.get("tool", "")), {"id": ev.get("callId"), "input": ev.get("input")})
    if kind == "tool_result":
        status = ev.get("status")
        return arc_shim.TaskEvent("tool-result", _clip(ev.get("result", "")), {"id": ev.get("callId"), "status": status})
    if kind == "reasoning" and ev.get("text"):
        return arc_shim.TaskEvent("thinking", _clip(ev["text"]))
    return None


def outcome(events: list[dict]) -> tuple[str, str]:
    """The run's session id and answer; a turn that did not complete fails."""
    session, answer, end = "", None, None
    for ev in events:
        if ev.get("type") == "session":
            session = str(ev.get("sessionId") or "")
        elif ev.get("type") == "final":
            answer = str(ev.get("text") or "")
        elif ev.get("type") == "status" and ev.get("phase") == "turn_end":
            end = (ev.get("reason") or {}).get("kind")
        elif ev.get("type") == "error":
            raise RuntimeError(f"dsh: {_clip(ev.get('message') or ev)}")
    if end not in (None, "completed"):
        raise RuntimeError(f"dsh ended the turn {end}")
    if answer is None:
        raise RuntimeError("dsh ended without an answer")
    return session, answer


class DshAdapter(arc_shim.Adapter):
    name = "harness-dsh"
    description = "DeepSeek Harness (dsh), its headless profile, one resumed session per contextId, model via the platform."
    version = "0.1.0"
    skills = [{"id": "code", "name": "code", "description": "Agentic coding in the workspace", "tags": ["code", "dsh"]}]

    def reply(self, prompt, history, session_id, context_id):
        cwd = WORKSPACE / (context_id or "stateless")
        cwd.mkdir(parents=True, exist_ok=True)
        key = arc_shim.state_key(session_id)
        home = cwd / ".arc" / f"dsh-{key}"
        saved = cwd / ".arc" / f"dsh-session-{key}"
        env = dict(os.environ, DSH_HOME=str(home), AGENTIDP_DSH_API_KEY=self.rt.api_key, AGENTIDP_INTUTIC_SESSION=session_id or "")
        profile = home / "profiles" / "headless"
        if not (profile / "cordis.yml").exists():
            # dsh lays a profile out on its first boot; the patch layer goes over it.
            self._run(["dsh", "--profile", "headless", "--help"], cwd, env)
        (profile / "cordis.patch.yml").write_text(patch(arc_shim.session_model_url(self.rt, session_id), self.rt.model_name,
                                                        arc_shim.local_mcp_url(self.rt), gated=_own_tools_gated()))
        if self.rt.system_message:
            (cwd / "AGENTS.md").write_text(self.rt.system_message + "\n")
        args = ["dsh", "--profile", "headless", "--json"]
        resume = saved.read_text().strip() if saved.exists() else ""
        if resume:
            args += ["--session-id", resume]
        task = arc_shim.current_task()
        events: list[dict] = []

        def on_line(line: str) -> None:
            try:
                ev = json.loads(line)
            except ValueError:
                return
            if not isinstance(ev, dict):
                return
            events.append(ev)
            out = step(ev)
            if out is not None and task is not None:
                task.emit(out)

        proc = arc_shim.run_cli(args + ["-"], cwd=cwd, env=env, on_line=on_line, stdin=prompt)
        if proc.returncode != 0 and not any(ev.get("type") == "final" for ev in events):
            raise RuntimeError(f"dsh exited {proc.returncode}: {(proc.stderr or proc.stdout).strip()[-600:]}")
        session, answer = outcome(events)
        if session and session != resume:
            saved.parent.mkdir(parents=True, exist_ok=True)
            saved.write_text(session)
        return answer

    @staticmethod
    def _run(args: list[str], cwd, env) -> None:
        proc = arc_shim.run_cli(args, cwd=cwd, env=env)
        if proc.returncode != 0:
            raise RuntimeError(f"{' '.join(args[:3])} exited {proc.returncode}: {(proc.stderr or proc.stdout).strip()[-400:]}")


if __name__ == "__main__":
    arc_shim.serve(DshAdapter, "You are a software engineering agent. Work in the current directory and answer briefly.")
