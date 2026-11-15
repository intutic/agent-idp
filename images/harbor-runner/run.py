"""Runs `harbor run` in Agent-IDP sandboxes and reports one summary line.

Everything after the script's own arguments goes to `harbor run`; the environment is the
platform's (agentidp_harbor:AgentIDPEnvironment), pointed at $AGENTIDP_SANDBOX_URL with the token
in $AGENTIDP_SANDBOX_TOKEN_FILE. After the run it prints a JSON summary (trials, errors, mean
reward and its standard error) and writes it to /dev/termination-log, so `kubectl get pod`
shows it, and to $AGENTIDP_SUMMARY_FILE when set.

With $AGENTIDP_REPLAY_AGENT set, it evaluates that ManagedAgent (in the pod's namespace) by
Replay (agentidp_harbor.replay): the agent's CLI, model, system message and MCP tools, on a key
minted for the run with a budget of $AGENTIDP_REPLAY_BUDGET_USD (default 5).
"""

import json
import math
import os
import subprocess
import sys
from pathlib import Path


def summarize(jobs_dir: Path) -> dict:
    rewards, errors, trials = [], 0, 0
    for result in jobs_dir.rglob("result.json"):
        try:
            data = json.loads(result.read_text())
        except (OSError, ValueError):
            continue
        if "verifier_result" not in data and "exception_info" not in data:
            continue  # the job's own result.json, not a trial's
        trials += 1
        if data.get("exception_info"):
            errors += 1
        vr = data.get("verifier_result") or {}
        reward = (vr.get("rewards") or {}).get("reward", vr.get("reward"))
        if isinstance(reward, (int, float)):
            rewards.append(float(reward))
    n = len(rewards)
    mean = sum(rewards) / n if n else None
    sem = math.sqrt(sum((r - mean) ** 2 for r in rewards) / (n - 1) / n) if n > 1 else None
    return {"trials": trials, "rewarded": n, "errors": errors, "meanReward": mean, "rewardSEM": sem}


def main() -> int:
    jobs_dir = Path(os.environ.get("AGENTIDP_JOBS_DIR", "/work/jobs"))
    cmd = ["harbor", "run", "-e", "agentidp_harbor:AgentIDPEnvironment", "-o", str(jobs_dir), *sys.argv[1:]]
    env, extra = dict(os.environ), {}
    kube = run = None
    if agent := os.environ.get("AGENTIDP_REPLAY_AGENT"):
        from agentidp_harbor import replay

        ns = Path("/var/run/secrets/kubernetes.io/serviceaccount/namespace").read_text().strip()
        kube = replay.Kube()
        work = jobs_dir.parent / "replay"
        work.mkdir(parents=True, exist_ok=True)
        plan, run = replay.prepare(kube, ns, agent, os.environ.get("AGENTIDP_REPLAY_BUDGET_USD", "5"), work)
        cmd += plan.args
        env |= plan.env
        extra = {"replay": {"agent": agent, "runIdentity": run, "notes": plan.notes,
                            "notExercised": "the harness container, guardian, guardrails, approvals and memory"}}
        print(f"replaying {agent} as: {' '.join(plan.args)}", *plan.notes, sep="\n  ", flush=True)
    else:
        print("running:", " ".join(cmd), flush=True)
    try:
        code = subprocess.call(cmd, env=env)
    finally:
        if run:
            replay.cleanup(kube, ns, run)
    summary = summarize(jobs_dir) | {"harborExitCode": code} | extra
    line = json.dumps(summary)
    print("summary:", line, flush=True)
    for target in (os.environ.get("AGENTIDP_SUMMARY_FILE"), "/dev/termination-log"):
        if target:
            try:
                Path(target).write_text(line)
            except OSError:
                pass
    return code


if __name__ == "__main__":
    sys.exit(main())
