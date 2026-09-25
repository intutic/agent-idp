#!/usr/bin/env python3
"""harness-sweagent: the SWE-Agent catalog harness on arc-shim.

Each turn is one `sweagent run` against the /workspace git repository with the prompt as the
problem statement (the contextId's earlier turns are prepended as context, since SWE-agent
itself is single-task), SWE-ReX's local deployment (the sandbox is the execution environment;
no Docker inside), and the model reached through litellm as an OpenAI-compatible provider at
AGENTIDP_MODEL_BASE_URL with the cost limits off (a platform model has no litellm price).
The workspace is committed after every turn: SWE-agent resets the repository to HEAD when a run
starts, and the commit is what carries one turn's edits into the next. The reply is the agent's
last message plus the submitted patch, read from the trajectory it writes.
"""

import json
import os
import pathlib
import shutil
import subprocess
import threading
import uuid

import arc_shim

SYSTEM_MESSAGE = "You are SWE-agent. Solve the task in the repository and submit."
WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
TRAJ_DIR = pathlib.Path(os.environ.get("SWE_AGENT_TRAJECTORY_DIR", "/root/trajectories"))
# Where SWE-agent stages its tool bundles in the deployment (hard-wired); SWE-ReX's local runtime
# copies them with copytree, which refuses an existing target, so each run starts from a clean one.
TOOLS_DIR = pathlib.Path("/root/tools")
GIT_ENV = {"GIT_AUTHOR_NAME": "harness", "GIT_AUTHOR_EMAIL": "harness@agentidp.local",
           "GIT_COMMITTER_NAME": "harness", "GIT_COMMITTER_EMAIL": "harness@agentidp.local"}


def _git(*args, cwd):
    return subprocess.run(["git", *args], cwd=cwd, env={**os.environ, **GIT_ENV}, capture_output=True, text=True, check=False)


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

    def reply(self, prompt, history, session_id, context_id):
        statement = prompt
        if history:
            prior = "\n".join(f"{t['role']}: {t['content']}" for t in history)
            statement = f"Earlier in this conversation:\n{prior}\n\nNow: {prompt}"
        run_id = uuid.uuid4().hex[:12]
        out_dir = TRAJ_DIR / run_id
        cmd = ["sweagent", "run",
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
            proc = subprocess.run(cmd, cwd=WORKSPACE, capture_output=True, text=True, timeout=1500)
            _git("add", "-A", cwd=WORKSPACE)
            _git("commit", "-q", "-m", f"turn {run_id}", cwd=WORKSPACE)
        trajs = list(out_dir.rglob("*.traj"))
        if not trajs:
            raise RuntimeError(f"sweagent exited {proc.returncode} without a trajectory: {(proc.stderr or proc.stdout).strip()[-600:]}")
        traj = json.loads(trajs[0].read_text())
        info = traj.get("info", {})
        steps = traj.get("trajectory", [])
        last = next((s.get("response") for s in reversed(steps) if s.get("response")), "")
        parts = [last.strip()] if last else []
        patch = info.get("submission")
        if patch:
            parts.append(f"Submitted patch:\n```diff\n{patch.strip()}\n```")
        if not parts:
            parts.append(f"SWE-agent finished with exit status {info.get('exit_status')!r}")
        return "\n\n".join(parts)


if __name__ == "__main__":
    arc_shim.serve(SWEAgentAdapter, SYSTEM_MESSAGE)
