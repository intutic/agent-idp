"""AgentIDPEnvironment against an in-memory stand-in for a Native SandboxService."""

import json
import logging
import uuid
from pathlib import Path

import httpx
import pytest
from harbor.models.task.config import EnvironmentConfig
from harbor.models.trial.paths import TrialPaths

from agentidp_harbor import AgentIDPEnvironment
from agentidp_harbor.environment import SandboxError


class FakeService:
    """Serves the Native flavor's /v1/sandboxes API from memory."""

    def __init__(self):
        self.sandboxes: dict[str, dict] = {}
        self.files: dict[str, bytes] = {}
        self.execs: list[dict] = []
        self.auth: list[str | None] = []

    digests_only = False

    def handler(self, request: httpx.Request) -> httpx.Response:
        self.auth.append(request.headers.get("authorization"))
        parts = request.url.path.strip("/").split("/")
        if request.method == "POST" and parts == ["v1", "sandboxes"]:
            body = json.loads(request.content)
            if self.digests_only and "@sha256:" not in body["image"]:
                return httpx.Response(400, json={"reason": "DigestRequired", "error": "pin it"})
            sid = str(uuid.uuid4())
            self.sandboxes[sid] = body
            return httpx.Response(201, json={"id": sid})
        sid = parts[2]
        if sid not in self.sandboxes:
            return httpx.Response(404, json={"error": f"no sandbox {sid}"})
        if request.method == "DELETE":
            del self.sandboxes[sid]
            return httpx.Response(204)
        if parts[3:] == ["exec"]:
            body = json.loads(request.content)
            self.execs.append(body)
            return httpx.Response(200, json={"exitCode": 3 if "fail" in body["command"] else 0, "stdout": "out", "stderr": ""})
        if parts[3:] == ["files"]:
            path = request.url.params["path"]
            if request.method == "PUT":
                self.files[path] = request.content
                return httpx.Response(204)
            if path not in self.files:
                return httpx.Response(404, json={"error": "no such file"})
            return httpx.Response(200, content=self.files[path])
        return httpx.Response(405)


@pytest.fixture
def env(tmp_path: Path):
    service = FakeService()
    token = tmp_path / "token"
    token.write_text("sa-token\n")
    (tmp_path / "environment").mkdir()
    e = AgentIDPEnvironment(
        environment_dir=tmp_path / "environment", environment_name="task", session_id="task__abc__env",
        trial_paths=TrialPaths(tmp_path / "trial"), task_env_config=EnvironmentConfig(docker_image="alexgshaw/task:1"),
        logger=logging.getLogger("test"), url="http://sandboxes.example", token_file=str(token), ttl_seconds=600)
    e._client = httpx.AsyncClient(base_url="http://sandboxes.example", transport=httpx.MockTransport(service.handler))
    return e, service


async def test_a_trial_end_to_end(env, tmp_path):
    e, service = env
    await e.start(force_build=False)
    (created,) = service.sandboxes.values()
    assert created["image"] == "alexgshaw/task:1"
    assert created["ttlSeconds"] == 600
    assert service.auth[0] == "Bearer sa-token"

    res = await e.exec("echo hi", cwd="/app", env={"A": "1"}, timeout_sec=30)
    assert (res.return_code, res.stdout) == (0, "out")
    assert service.execs[-1] == {"command": "bash -c 'echo hi'", "cwd": "/app", "env": {"A": "1"}, "timeoutSeconds": 30}
    assert (await e.exec("fail")).return_code == 3

    src = tmp_path / "solve.sh"
    src.write_text("#!/bin/sh\n")
    await e.upload_file(src, "/solution/solve.sh")
    await e.download_file("/solution/solve.sh", tmp_path / "back" / "solve.sh")
    assert (tmp_path / "back" / "solve.sh").read_text() == "#!/bin/sh\n"

    await e.stop(delete=True)
    assert service.sandboxes == {}


async def test_a_directory_mounted_from_a_configmap_uploads_its_files(env, tmp_path):
    import io
    import tarfile
    e, service = env
    await e.start(force_build=False)
    # A ConfigMap volume: each file is a link into ..data, itself a link to a timestamped dir.
    mount = tmp_path / "tests"
    (mount / "..2026_11_15").mkdir(parents=True)
    (mount / "..2026_11_15" / "test.sh").write_text("exit 0\n")
    (mount / "..data").symlink_to("..2026_11_15")
    (mount / "test.sh").symlink_to("..data/test.sh")
    await e.upload_dir(mount, "/tests")
    (staged,) = [v for k, v in service.files.items() if k.startswith("/tmp/agentidp-upload-")]
    with tarfile.open(fileobj=io.BytesIO(staged)) as tar:
        members = {m.name: m for m in tar.getmembers()}
        assert sorted(members) == [".", "./test.sh"]
        assert members["./test.sh"].isfile() and tar.extractfile("./test.sh").read() == b"exit 0\n"


async def test_a_user_other_than_root_runs_through_su(env):
    e, service = env
    await e.start(force_build=False)
    await e.exec("whoami", user="agent")
    assert service.execs[-1]["command"] == "su agent -s /bin/bash -c 'bash -c whoami'"
    await e.exec("set -o pipefail; true")
    assert service.execs[-1]["command"] == "bash -c 'set -o pipefail; true'"
    assert service.execs[-1]["timeoutSeconds"] == 3600, "no timeout from Harbor means the server's maximum"


async def test_refusals(env, tmp_path):
    e, _ = env
    with pytest.raises(SandboxError, match="not started"):
        await e.exec("true")
    await e.start(force_build=False)
    with pytest.raises(SandboxError, match="404"):
        await e.download_file("/missing", tmp_path / "x")


def test_a_task_without_a_prebuilt_image_is_refused(tmp_path):
    (tmp_path / "environment").mkdir()
    with pytest.raises(ValueError, match="docker_image"):
        AgentIDPEnvironment(
            environment_dir=tmp_path / "environment", environment_name="task", session_id="s",
            trial_paths=TrialPaths(tmp_path / "trial"), task_env_config=EnvironmentConfig(),
            logger=logging.getLogger("test"), url="http://x")


async def test_a_service_that_runs_only_pinned_images_gets_the_tag_pinned(env, monkeypatch):
    e, service = env
    service.digests_only = True

    async def pin(image):
        return "docker.io/alexgshaw/task@sha256:" + "cd" * 32
    monkeypatch.setattr("agentidp_harbor.registry.pin", pin)
    await e.start(force_build=False)
    (created,) = service.sandboxes.values()
    assert created["image"] == "docker.io/alexgshaw/task@sha256:" + "cd" * 32


async def test_a_full_service_is_waited_out(env, monkeypatch):
    e, service = env
    answers = [429, 429]
    real = service.handler

    def handler(request):
        if request.method == "POST" and request.url.path == "/v1/sandboxes" and answers:
            answers.pop()
            return httpx.Response(429, json={"error": "at most 1"})
        return real(request)
    e._client = httpx.AsyncClient(base_url="http://sandboxes.example", transport=httpx.MockTransport(handler))

    async def fast(_):
        return None
    monkeypatch.setattr("agentidp_harbor.environment.asyncio.sleep", fast)
    await e.start(force_build=False)
    assert len(service.sandboxes) == 1 and not answers


async def test_a_compose_task_runs_in_a_docker_sandbox(tmp_path):
    """A docker-compose.yaml (or a Dockerfile and no image) makes one Docker sandbox: its daemon
    is started, the task's services built and started with Harbor's compose files, and the
    trial's commands and files go into the main service."""
    service = FakeService()
    envdir = tmp_path / "environment"
    envdir.mkdir()
    (envdir / "Dockerfile").write_text("FROM busybox\n")
    (envdir / "docker-compose.yaml").write_text("services:\n  db: {image: redis}\n")
    e = AgentIDPEnvironment(
        environment_dir=envdir, environment_name="task", session_id="Task__abc.env",
        trial_paths=TrialPaths(tmp_path / "trial"), task_env_config=EnvironmentConfig(),
        logger=logging.getLogger("test"), url="http://sandboxes.example", ttl_seconds=600)
    e._client = httpx.AsyncClient(base_url="http://sandboxes.example", transport=httpx.MockTransport(service.handler))
    assert e.capabilities.docker_compose

    await e.start(force_build=False)
    (created,) = service.sandboxes.values()
    assert created == {"image": "docker:28.3.3-dind", "docker": True, "ttlSeconds": 600}
    commands = [x["command"] for x in service.execs]
    assert any("dockerd-entrypoint.sh dockerd" in c and "setsid" in c for c in commands)
    assert all(c.startswith("sh -c ") for c in commands), "the Docker host (Alpine) has no bash"
    compose = [c for c in commands if "docker compose" in c]
    build = next(c for c in compose if " build" in c)
    assert "-p task--abc-env" in build
    assert "-f /harbor/compose/docker-compose-build.yaml" in build, "no docker_image: the main service is built"
    assert "-f /harbor/environment/docker-compose.yaml" in build
    assert any(" up -d" in c for c in compose)
    assert "/harbor/environment/" in " ".join(service.files) or any("/harbor/environment" in c for c in commands)

    await e.exec("echo hi", cwd="/app")
    last = service.execs[-1]["command"]
    assert "exec -T -w /app main bash -lc" in last and "echo hi" in last

    await e.stop(delete=True)
    assert any("down --remove-orphans" in x["command"] for x in service.execs)
    assert service.sandboxes == {}


def test_a_task_without_an_image_or_a_dockerfile_is_refused(tmp_path):
    (tmp_path / "environment").mkdir()
    with pytest.raises(ValueError, match="needs a task image"):
        AgentIDPEnvironment(
            environment_dir=tmp_path / "environment", environment_name="task", session_id="s",
            trial_paths=TrialPaths(tmp_path / "trial"), task_env_config=EnvironmentConfig(),
            logger=logging.getLogger("test"), url="http://sandboxes.example")
