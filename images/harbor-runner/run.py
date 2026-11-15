"""Runs `harbor run` in Agent-IDP sandboxes and reports one summary line.

Everything after the script's own arguments goes to `harbor run`; the environment is the
platform's (agentidp_harbor:AgentIDPEnvironment), pointed at $AGENTIDP_SANDBOX_URL with the token
in $AGENTIDP_SANDBOX_TOKEN_FILE. After the run it prints a JSON summary (trials, errors, mean
reward and its standard error) and writes it to /dev/termination-log, so `kubectl get pod`
shows it, and to $AGENTIDP_SUMMARY_FILE when set.

With $AGENTIDP_REPLAY_AGENT set, it evaluates that ManagedAgent (in the pod's namespace) by
Replay (agentidp_harbor.replay): the agent's CLI, model, system message and MCP tools, on a key
minted for the run with a budget of $AGENTIDP_REPLAY_BUDGET_USD (default 5).

With $AGENTIDP_BRIDGE_AGENT set, it evaluates that ManagedAgent by Bridge (agentidp_harbor.bridge):
a clone per trial, with the trial's sandbox as an MCP tool, asked over A2A through the gateway.

With $AGENTIDP_RESULTS_URL set (s3://<bucket>/<prefix>), it uploads each job's directory (trials,
trajectories, verifier output) and its summary.json to <prefix>/<namespace>/<job name>/, with the
standard AWS variables (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_ENDPOINT_URL for MinIO and
other S3-compatible stores). A failed upload fails the run: the results would otherwise be lost
with the pod.
"""

import json
import math
import os
import subprocess
import sys
from pathlib import Path


def summarize(jobs_dir: Path) -> dict:
    rewards, errors, trials, messages = [], 0, 0, []
    for result in jobs_dir.rglob("result.json"):
        try:
            data = json.loads(result.read_text())
        except (OSError, ValueError):
            continue
        if "verifier_result" not in data and "exception_info" not in data:
            continue  # the job's own result.json, not a trial's
        trials += 1
        if exc := data.get("exception_info"):
            errors += 1
            if len(messages) < 5:
                messages.append(f"{exc.get('exception_type', '')}: {exc.get('exception_message', '')}"[:300])
        vr = data.get("verifier_result") or {}
        reward = (vr.get("rewards") or {}).get("reward", vr.get("reward"))
        if isinstance(reward, (int, float)):
            rewards.append(float(reward))
    n = len(rewards)
    mean = sum(rewards) / n if n else None
    sem = math.sqrt(sum((r - mean) ** 2 for r in rewards) / (n - 1) / n) if n > 1 else None
    out = {"trials": trials, "rewarded": n, "errors": errors, "meanReward": mean, "rewardSEM": sem}
    if messages:
        out["exceptions"] = messages
    return out


def upload(jobs_dir: Path, url: str, namespace: str, line: str) -> list[str]:
    """Uploads every job under jobs_dir, with the run's summary, and answers where they went."""
    import boto3

    bucket, _, prefix = url.removeprefix("s3://").partition("/")
    if not url.startswith("s3://") or not bucket:
        raise ValueError(f"AGENTIDP_RESULTS_URL {url!r} is not s3://<bucket>/<prefix>")
    s3 = boto3.client("s3", region_name=os.environ.get("AWS_REGION") or os.environ.get("AWS_DEFAULT_REGION") or "us-east-1")
    base = "/".join(p for p in (prefix.strip("/"), namespace) if p)
    places = []
    for job in sorted(d for d in jobs_dir.iterdir() if d.is_dir()):
        for f in sorted(job.rglob("*")):
            if f.is_file():
                s3.upload_file(str(f), bucket, f"{base}/{f.relative_to(jobs_dir).as_posix()}")
        s3.put_object(Bucket=bucket, Key=f"{base}/{job.name}/summary.json", Body=line.encode(),
                      ContentType="application/json")
        places.append(f"s3://{bucket}/{base}/{job.name}/")
    return places


def main() -> int:
    jobs_dir = Path(os.environ.get("AGENTIDP_JOBS_DIR", "/work/jobs"))
    cmd = ["harbor", "run", "-e", "agentidp_harbor:AgentIDPEnvironment", "-o", str(jobs_dir), *sys.argv[1:]]
    env, extra = dict(os.environ), {}
    kube = run = None
    if agent := os.environ.get("AGENTIDP_REPLAY_AGENT"):
        from agentidp_harbor import replay

        ns = _namespace()
        kube = replay.Kube()
        work = jobs_dir.parent / "replay"
        work.mkdir(parents=True, exist_ok=True)
        plan, run = replay.prepare(kube, ns, agent, os.environ.get("AGENTIDP_REPLAY_BUDGET_USD", "5"), work)
        cmd += plan.args
        env |= plan.env
        extra = {"replay": {"agent": agent, "runIdentity": run, "notes": plan.notes,
                            "notExercised": "the harness container, guardian, guardrails, approvals and memory"}}
        print(f"replaying {agent} as: {' '.join(plan.args)}", *plan.notes, sep="\n  ", flush=True)
    elif bridged := os.environ.get("AGENTIDP_BRIDGE_AGENT"):
        cmd += ["-a", "agentidp_harbor.bridge:BridgeAgent"]
        extra = {"bridge": {"agent": bridged}}
        print("running:", " ".join(cmd), flush=True)
    else:
        print("running:", " ".join(cmd), flush=True)
    try:
        code = subprocess.call(cmd, env=env)
    finally:
        if run:
            replay.cleanup(kube, ns, run)
    summary = summarize(jobs_dir) | {"harborExitCode": code} | extra
    if url := os.environ.get("AGENTIDP_RESULTS_URL"):
        ns = os.environ.get("AGENTIDP_NAMESPACE") or _namespace()
        try:
            summary["results"] = upload(jobs_dir, url, ns, json.dumps(summary))
        except Exception as err:  # noqa: BLE001 — any failure loses the results: say so, fail the run
            summary["uploadError"] = f"{type(err).__name__}: {err}"
            code = code or 1
    line = json.dumps(summary)
    print("summary:", line, flush=True)
    for target in (os.environ.get("AGENTIDP_SUMMARY_FILE"), "/dev/termination-log"):
        if target:
            try:
                Path(target).write_text(line)
            except OSError:
                pass
    return code


def _namespace() -> str:
    try:
        return Path("/var/run/secrets/kubernetes.io/serviceaccount/namespace").read_text().strip()
    except OSError:
        return "default"


if __name__ == "__main__":
    sys.exit(main())
