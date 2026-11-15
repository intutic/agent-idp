import json
import sys
import types
from pathlib import Path

import run


def trial(jobs: Path, job: str, name: str, reward=None, exc=False):
    d = jobs / job / name
    (d / "agent").mkdir(parents=True)
    (d / "agent" / "trajectory.json").write_text("{}")
    data = {"verifier_result": {"rewards": {"reward": reward}} if reward is not None else None}
    if exc:
        data["exception_info"] = {"exception_type": "AgentTimeoutError", "exception_message": "after 120 s"}
    (d / "result.json").write_text(json.dumps(data))


def test_summarize_counts_each_trial_once(tmp_path):
    trial(tmp_path, "j1", "a", reward=1.0)
    trial(tmp_path, "j1", "b", reward=0.0, exc=True)
    (tmp_path / "j1" / "result.json").write_text(json.dumps({"stats": {}}))  # the job's own
    s = run.summarize(tmp_path)
    assert (s["trials"], s["rewarded"], s["errors"], s["meanReward"]) == (2, 2, 1, 0.5)
    assert s["exceptions"] == ["AgentTimeoutError: after 120 s"]


def test_upload_puts_every_file_and_the_summary_under_the_namespace(tmp_path, monkeypatch):
    trial(tmp_path, "2026-11-15__08-00-00", "a", reward=1.0)
    puts = []

    class S3:
        def upload_file(self, path, bucket, key):
            puts.append((bucket, key, Path(path).read_text()))

        def put_object(self, Bucket, Key, Body, ContentType):
            puts.append((Bucket, Key, Body.decode()))

    monkeypatch.setitem(sys.modules, "boto3", types.SimpleNamespace(client=lambda *a, **k: S3()))
    where = run.upload(tmp_path, "s3://models/evals/", "team-a", '{"trials": 1}')
    assert where == ["s3://models/evals/team-a/2026-11-15__08-00-00/"]
    keys = {k for _, k, _ in puts}
    assert keys == {
        "evals/team-a/2026-11-15__08-00-00/a/agent/trajectory.json",
        "evals/team-a/2026-11-15__08-00-00/a/result.json",
        "evals/team-a/2026-11-15__08-00-00/summary.json",
    }
    assert ("models", "evals/team-a/2026-11-15__08-00-00/summary.json", '{"trials": 1}') in puts
