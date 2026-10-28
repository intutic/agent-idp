#!/usr/bin/env python3
"""harness-cline: the Cline CLI on arc-shim, in print mode (`cline --json`), one run per turn.

Cline's Agent Client Protocol mode (`cline --acp`, 3.0.73) cannot reach the platform's model: it
takes its provider from CLINE_PROVIDER but not the base URL saved for it, so an OpenAI-compatible
provider calls api.openai.com. Print mode reads the saved provider whole, so each turn runs
`cline --json -- <turn>` in the conversation's working directory with a HOME of the
conversation's own, where `cline auth` and `cline mcp add` save the provider (the session's
model URL, which adds the session header) and the bound tools as one MCP server, the shim's
localhost one; naming the provider on the command line would drop its saved base URL too. Print mode cannot resume
a session (`--id` is interactive only), so a turn's prompt carries the conversation so far, kept
in the conversation's transcript in the workspace (it outlives a restart); the workspace keeps the
files. Its JSON events are the turn's steps; a cancel stops the run. The
system message is the working directory's AGENTS.md, which Cline reads as standing rules.
"""

import json
import os
import pathlib

import arc_shim

WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
_OUTPUT_LIMIT = 4000
# Each conversation's HOME is its own: the hooks are linked there (arc_shim.wait_intutic_hooks).
arc_shim.HOOKS_LINKED_BY_FAMILY = True


def _clip(text: str) -> str:
    return text if len(text) <= _OUTPUT_LIMIT else text[:_OUTPUT_LIMIT] + "…"


def turn_text(prompt: str, transcript: arc_shim.Transcript) -> str:
    """The prompt Cline gets: the conversation so far, then this turn's message. Cline reads a
    one-word argument as a command, so the text always holds whitespace."""
    text = transcript.preface(prompt)
    return text if any(c.isspace() for c in text) else text + "\n"


def step(line: str):
    """The TaskEvent for one line of `cline --json`, or None."""
    try:
        doc = json.loads(line)
    except ValueError:
        return None
    ev = doc.get("event") if isinstance(doc, dict) else None
    if doc.get("type") != "agent_event" or not isinstance(ev, dict):
        return None
    kind, content = ev.get("type"), ev.get("contentType")
    if kind == "content_end" and content == "reasoning" and ev.get("reasoning"):
        return arc_shim.TaskEvent("thinking", _clip(str(ev["reasoning"])))
    if kind == "content_start" and content == "tool":
        return arc_shim.TaskEvent("tool-use", str(ev.get("toolName", "")), {"id": ev.get("toolCallId"), "input": ev.get("input")})
    if kind == "content_end" and content == "tool":
        failed = bool(ev.get("error"))
        output = ev.get("error") if failed else ev.get("output")
        text = output if isinstance(output, str) else json.dumps(output)
        return arc_shim.TaskEvent("tool-result", _clip(text or ""), {"id": ev.get("toolCallId"), "status": "failed" if failed else "completed"})
    return None


# Cline's hooks cannot refuse one call: a PreToolUse hook that does stops the run (cline 3.0.73's
# command hooks have cancel, not skip), and its reason is not in the output. A run stopped so,
# not cancelled by the platform, is answered with this: the policy's record (the decision log, an
# ApprovalRequest for a held call) has the reason.
HOOK_STOPPED = ("Cline's run was stopped by its PreToolUse hook: the platform's policy refused or held a tool "
                "call, which did not run.")


def result(stdout: str, cancelled: bool = False) -> str:
    """The turn's answer: run_result's text, when the run completed; HOOK_STOPPED when a tool call's
    hook stopped it; otherwise the turn fails."""
    answer, errors, hooked = None, [], False
    for line in stdout.splitlines():
        try:
            doc = json.loads(line)
        except ValueError:
            continue
        if not isinstance(doc, dict):
            continue
        if doc.get("type") == "hook_event" and doc.get("hookEventName") != "agent_error":
            hooked = doc.get("hookEventName") == "tool_call"  # a tool call's hook, and no result after it
        if doc.get("type") == "run_result":
            if doc.get("finishReason") == "aborted" and hooked and not cancelled:
                answer = HOOK_STOPPED
                continue
            if doc.get("finishReason") != "completed":
                raise RuntimeError(f"cline finished {doc.get('finishReason')}: " + (str(doc.get("text") or "") or "; ".join(errors))[-600:])
            answer = doc.get("text") or ""
        elif doc.get("type") == "error":
            errors.append(str(doc.get("message", "")))
        elif doc.get("type") == "agent_event" and (doc.get("event") or {}).get("type") == "error":
            errors.append(str(((doc["event"].get("error") or {}).get("message")) or "error"))
    if answer is None:
        raise RuntimeError("cline ended without a result")
    return answer


class ClineAdapter(arc_shim.Adapter):
    name = "harness-cline"
    description = "The Cline CLI in print mode, one run per turn in the contextId's working directory, model via the platform."
    version = "0.1.0"
    skills = [{"id": "code", "name": "code", "description": "Agentic coding in the workspace", "tags": ["code", "cline"]}]

    def reply(self, prompt, history, session_id, context_id):
        cwd = WORKSPACE / (context_id or "stateless")
        cwd.mkdir(parents=True, exist_ok=True)
        home = cwd / ".arc" / f"home-{arc_shim.state_key(session_id)}"
        home.mkdir(parents=True, exist_ok=True)
        arc_shim.link_intutic_hooks(home)  # the policy's hook gates, in this HOME's ~/.cline/hooks
        env = dict(os.environ, HOME=str(home), CLINE_NO_AUTO_UPDATE="1")
        env.pop("CLINE_PROVIDER", None)  # the saved provider, whole
        # Cline's own commands write its provider and MCP server (their files' shape is Cline's).
        self._setup(["cline", "auth", "-p", "openai", "-k", self.rt.api_key, "-m", self.rt.model_name,
                     "-b", arc_shim.session_model_url(self.rt, session_id)], cwd, env)
        mcp = home / ".cline" / "data" / "settings" / "cline_mcp_settings.json"
        if mcp.exists():
            mcp.unlink()
        tools = arc_shim.local_mcp_url(self.rt)
        if tools:
            self._setup(["cline", "mcp", "add", "agentidp", tools, "--transport", "streamableHttp", "--yes"], cwd, env)
        if self.rt.system_message:
            (cwd / "AGENTS.md").write_text(self.rt.system_message + "\n")
        task = arc_shim.current_task()

        def on_line(line: str) -> None:
            ev = step(line)
            if ev is not None and task is not None:
                task.emit(ev)

        # No -P or -m: naming the provider drops its saved base URL (as ACP mode does); the saved
        # provider and its model are the last used ones.
        transcript = arc_shim.Transcript(home / "transcript.jsonl")
        args = ["cline", "--json", "--auto-approve", "true", "--", turn_text(prompt, transcript)]
        proc = arc_shim.run_cli(args, cwd=cwd, env=env, on_line=on_line)
        if proc.returncode != 0 and '"run_result"' not in proc.stdout:
            raise RuntimeError(f"cline exited {proc.returncode}: {(proc.stderr or proc.stdout).strip()[-600:]}")
        answer = result(proc.stdout, cancelled=task is not None and task.cancel_requested)
        transcript.append(prompt, answer)
        return answer

    @staticmethod
    def _setup(args: list[str], cwd, env) -> None:
        proc = arc_shim.run_cli(args, cwd=cwd, env=env)
        if proc.returncode != 0:
            raise RuntimeError(f"{' '.join(args[:3])} exited {proc.returncode}: {(proc.stderr or proc.stdout).strip()[-400:]}")


if __name__ == "__main__":
    arc_shim.serve(ClineAdapter, "You are Cline, a software engineering agent. Work in the current directory and answer briefly.")
