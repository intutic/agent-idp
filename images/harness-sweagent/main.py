#!/usr/bin/env python3
"""harness-sweagent: the SWE-Agent catalog harness on arc-shim.

Each turn is one `sweagent run` against the /workspace git repository with the prompt as the
problem statement (the contextId's earlier turns are prepended as context, since SWE-agent
itself is single-task), SWE-ReX's local deployment (the sandbox is the execution environment;
no Docker inside), and the model reached through litellm as an OpenAI-compatible provider at
AGENTIDP_MODEL_BASE_URL with the cost limits off (a platform model has no litellm price).
The workspace is committed after every turn: SWE-agent resets the repository to HEAD when a run
starts, and the commit is what carries one turn's edits into the next. The reply is the model's
last message plus the submitted patch, read from the trajectory it writes.

The agent's bound tools join SWE-agent's own as one more tool bundle, written for each run: a
command per tool (agentidp_tool.py under the tool's command name) that calls it through the
shim's local MCP server, so SWE-agent offers them to the model as functions next to bash and the
editor. Model calls carry the session header through litellm's extra_headers.
"""

import json
import os
import pathlib
import re
import shutil
import subprocess
import threading
import uuid

import yaml

import arc_shim

SYSTEM_MESSAGE = "You are SWE-agent. Solve the task in the repository and submit."
WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
TRAJ_DIR = pathlib.Path(os.environ.get("SWE_AGENT_TRAJECTORY_DIR", "/root/trajectories"))
# Where SWE-agent stages its tool bundles in the deployment (hard-wired); SWE-ReX's local runtime
# copies them with copytree, which refuses an existing target, so each run starts from a clean one.
TOOLS_DIR = pathlib.Path("/root/tools")
DEFAULT_CONFIG = pathlib.Path("/opt/swe-agent/config/default.yaml")
TOOL_SCRIPT = pathlib.Path(__file__).with_name("agentidp_tool.py")
# SWE-agent's argument names (sweagent/tools/commands.py ARGUMENT_NAME_PATTERN).
ARGUMENT_NAME = re.compile(r"^[a-zA-Z_][a-zA-Z0-9_-]+$")
GIT_ENV = {"GIT_AUTHOR_NAME": "harness", "GIT_AUTHOR_EMAIL": "harness@agentidp.local",
           "GIT_COMMITTER_NAME": "harness", "GIT_COMMITTER_EMAIL": "harness@agentidp.local"}


def _git(*args, cwd):
    return subprocess.run(["git", *args], cwd=cwd, env={**os.environ, **GIT_ENV}, capture_output=True, text=True, check=False)


def _command(tool):
    """A bound tool as a SWE-agent command definition, and what its script needs to call it.
    Each top-level parameter becomes a `--name value` argument; arrays and objects are offered as
    JSON-encoded strings (a command argument is one shell word). A tool whose parameter names
    SWE-agent cannot take gets one JSON-encoded `arguments` argument instead."""
    props = (tool.parameters or {}).get("properties") or {}
    required = set((tool.parameters or {}).get("required") or [])
    types = {name: (p.get("type") if isinstance(p.get("type"), str) else "string") for name, p in props.items()}
    json_arguments = not all(ARGUMENT_NAME.match(name) for name in props)
    if json_arguments:
        args = [{"name": "arguments", "type": "string", "required": bool(props),
                 "description": "The call's arguments as a JSON object matching this schema: " + json.dumps(tool.parameters),
                 "argument_format": "--arguments {{value}}"}]
    else:
        args = []
        for name in sorted(props, key=lambda n: n not in required):  # SWE-agent: required first
            p, kind = props[name], types[name]
            arg = {"name": name, "required": name in required, "argument_format": f"--{name} {{{{value}}}}",
                   "type": kind if kind in ("string", "integer", "number", "boolean") else "string",
                   "description": (p.get("description") or name) + (" (JSON-encoded)" if kind in ("array", "object") else "")}
            if isinstance(p.get("enum"), list) and all(isinstance(v, str) for v in p["enum"]):
                arg["enum"] = p["enum"]
            args.append(arg)
    return ({"docstring": tool.description or tool.name, "arguments": args},
            {"tool": tool.name, "types": types, "json_arguments": json_arguments})


def write_tool_bundle(tools, url, root):
    """Write the agentidp_tools bundle for tools under root; returns its path."""
    bundle = root / "agentidp_tools"
    (bundle / "bin").mkdir(parents=True, exist_ok=True)
    config, commands = {}, {}
    for tool in tools:
        # tool_ keeps a tool clear of SWE-agent's own commands and of shell builtins (echo, test).
        name = "tool_" + re.sub(r"[^A-Za-z0-9_]", "_", tool.name)
        while name in config:
            name += "_"
        config[name], commands[name] = _command(tool)
        shutil.copy(TOOL_SCRIPT, bundle / "bin" / name)
        (bundle / "bin" / name).chmod(0o755)
    (bundle / "config.yaml").write_text(yaml.safe_dump({"tools": config}, sort_keys=False))
    (bundle / "tools.json").write_text(json.dumps({"url": url, "commands": commands}))
    return bundle


class SWEAgentAdapter(arc_shim.Adapter):
    name = "harness-sweagent"
    description = "SWE-agent (local SWE-ReX deployment) over an OpenAI-compatible model; one problem statement per turn against /workspace."
    version = "0.1.0"
    skills = [{"id": "code", "name": "code", "description": "Resolve a task in the repository and submit a patch", "tags": ["code", "swe-agent"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self._lock = threading.Lock()
        WORKSPACE.mkdir(parents=True, exist_ok=True)
        TRAJ_DIR.mkdir(parents=True, exist_ok=True)
        if not (WORKSPACE / ".git").exists():
            _git("init", "-q", cwd=WORKSPACE)
            _git("commit", "-q", "--allow-empty", "-m", "workspace", cwd=WORKSPACE)
        # The shim's own state (its tasks, contract 0.3 §3a) is not the agent's work: ignored, it
        # survives SWE-agent's `git clean -fdq` and stays out of the turn commits and the patch.
        exclude = WORKSPACE / ".git" / "info" / "exclude"
        exclude.parent.mkdir(parents=True, exist_ok=True)
        excluded = exclude.read_text().splitlines() if exclude.exists() else []
        if "/.arc/" not in excluded:
            with exclude.open("a") as f:
                f.write("/.arc/\n")
        if _git("ls-files", "--error-unmatch", ".arc", cwd=WORKSPACE).returncode == 0:
            # An earlier version committed it.
            _git("rm", "-r", "-q", "--cached", ".arc", cwd=WORKSPACE)
            _git("commit", "-q", "-m", "stop tracking .arc", cwd=WORKSPACE)

    def reply(self, prompt, history, session_id, context_id):
        statement = prompt
        if history:
            prior = "\n".join(f"{t['role']}: {t['content']}" for t in history)
            statement = f"Earlier in this conversation:\n{prior}\n\nNow: {prompt}"
        run_id = uuid.uuid4().hex[:12]
        out_dir = TRAJ_DIR / run_id
        out_dir.mkdir(parents=True)
        config = yaml.safe_load(DEFAULT_CONFIG.read_text())
        config["agent"].setdefault("model", {})["completion_kwargs"] = {"extra_headers": self.rt.model_headers(session_id),
                                                                         "timeout": arc_shim.model_timeout()}
        tools = arc_shim.bound_tools(self.rt)
        if tools:
            bundle = write_tool_bundle(tools, arc_shim.local_mcp_url(self.rt), out_dir)
            config["agent"]["tools"]["bundles"].append({"path": str(bundle)})
        config_path = out_dir / "config.yaml"
        config_path.write_text(yaml.safe_dump(config, sort_keys=False))
        cmd = ["sweagent", "run", "--config", str(config_path),
               f"--agent.model.name=openai/{self.rt.model_name}",
               f"--agent.model.api_base={self.rt.model_base_url}",
               f"--agent.model.api_key={self.rt.api_key}",
               "--agent.model.per_instance_cost_limit=0", "--agent.model.total_cost_limit=0",
               "--agent.model.per_instance_call_limit=40",
               "--env.deployment.type=local",
               "--env.repo.type=preexisting", f"--env.repo.repo_name={WORKSPACE.name}",
               f"--problem_statement.text={statement}", f"--problem_statement.id={run_id}",
               f"--output_dir={out_dir}"]
        with self._lock:
            shutil.rmtree(TOOLS_DIR, ignore_errors=True)
            proc = arc_shim.run_cli(cmd, cwd=WORKSPACE)
            _git("add", "-A", cwd=WORKSPACE)
            _git("commit", "-q", "-m", f"turn {run_id}", cwd=WORKSPACE)
        trajs = list(out_dir.rglob("*.traj"))
        if not trajs:
            raise RuntimeError(f"sweagent exited {proc.returncode} without a trajectory: {(proc.stderr or proc.stdout).strip()[-600:]}")
        traj = json.loads(trajs[0].read_text())
        info = traj.get("info", {})
        steps = traj.get("trajectory", [])
        # The model's last message: SWE-agent's own exit notes are steps too, with no model query.
        last = next((s.get("response") for s in reversed(steps)
                     if s.get("response") and any(m.get("role") for m in s.get("query") or [])), "")
        parts = [last.strip()] if last else []
        patch = info.get("submission")
        if patch:
            parts.append(f"Submitted patch:\n```diff\n{patch.strip()}\n```")
        if not parts:
            parts.append(f"SWE-agent finished with exit status {info.get('exit_status')!r}")
        return "\n\n".join(parts)


if __name__ == "__main__":
    arc_shim.serve(SWEAgentAdapter, SYSTEM_MESSAGE)
