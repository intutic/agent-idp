"""Harbor trials in Agent-IDP sandboxes.

Load it with ``harbor run -e agentidp_harbor:AgentIDPEnvironment --ek url=<service URL>`` (or
``environment.import_path`` in a job config). Each trial's environment is one sandbox of a
SandboxService of the Native flavor (docs/guides/harbor.md): started from the task's
``docker_image``, its commands and files through the service's ``/v1/sandboxes`` API, deleted on
``stop``. The service decides the runtime (gVisor, Kata, a SandboxClass), the network and the
limits; Harbor only asks for sandboxes.

A task with a ``docker-compose.yaml``, or a Dockerfile and no ``docker_image``, runs instead in one
Docker sandbox (a service with ``native.docker`` on a Kata class) with its own Docker daemon, which
builds and starts the task's services (``dind.py``).

Options (``--ek key=value``):
    url         the service's URL (its ``status.url``); default ``$AGENTIDP_SANDBOX_URL``
    token_file  a bearer token's file, re-read on each call (a projected ServiceAccount token);
                default ``$AGENTIDP_SANDBOX_TOKEN_FILE``
    ttl_seconds how long an unused sandbox lives (default 3600)
    dind_image  a Docker sandbox's image, with dockerd and docker compose (default docker:28.3.3-dind)
"""

from __future__ import annotations

import asyncio
import io
import os
import shlex
import tarfile
import tempfile
from pathlib import Path
from typing import Any

import httpx

from . import registry
from .dind import DockerSandboxCompose
from harbor.environments.base import BaseEnvironment, ExecResult
from harbor.environments.capabilities import EnvironmentCapabilities
from harbor.models.trial.paths import EnvironmentPaths

# A sandbox may take a while to start: an image pull, a VM boot under Kata.
_CREATE_TIMEOUT = 600.0
_MAX_EXEC_SECONDS = 3600  # the sandbox server's ceiling (maxTimeout)
_DIND_IMAGE = "docker:28.3.3-dind"


class SandboxError(RuntimeError):
    """The sandbox service refused or failed a call."""


class AgentIDPEnvironment(BaseEnvironment):
    """One trial environment: one sandbox of an Agent-IDP SandboxService (Native flavor)."""

    def __init__(self, *args: Any, url: str | None = None, token_file: str | None = None,
                 ttl_seconds: int | str = 3600, dind_image: str = _DIND_IMAGE, **kwargs: Any) -> None:
        self._url = (url or os.environ.get("AGENTIDP_SANDBOX_URL", "")).rstrip("/")
        self._token_file = token_file or os.environ.get("AGENTIDP_SANDBOX_TOKEN_FILE", "")
        self._ttl = int(ttl_seconds)
        self._dind_image = dind_image
        self._id: str | None = None
        self._client: httpx.AsyncClient | None = None
        self._compose: DockerSandboxCompose | None = None
        # The sandbox's shell: Harbor's commands are bash, and a Docker sandbox's image (Alpine's
        # docker:dind) has only sh, as its host commands need.
        self._shell = "bash"
        super().__init__(*args, **kwargs)
        if not self._url:
            raise ValueError("AgentIDPEnvironment needs the sandbox service's URL: --ek url=... or AGENTIDP_SANDBOX_URL")

    @staticmethod
    def type() -> str:
        return "agentidp"

    @property
    def capabilities(self) -> EnvironmentCapabilities:
        # The service's NetworkPolicy decides egress (native.egress), not the task: a task that asks
        # for no network runs in a service without internet egress, which is the default. Compose
        # tasks run in a Docker sandbox, where Harbor's no-network overlay applies to main.
        return EnvironmentCapabilities(disable_internet=True, docker_compose=True)

    @property
    def _docker_mode(self) -> bool:
        """The task needs a Docker sandbox: services to compose, or an image to build."""
        return ((self.environment_dir / "docker-compose.yaml").exists() or bool(self.extra_docker_compose_paths)
                or not self.task_env_config.docker_image)

    @property
    def _uses_compose(self) -> bool:
        return self._docker_mode

    def _validate_definition(self) -> None:
        if self.task_env_config.docker_image or (self.environment_dir / "docker-compose.yaml").exists():
            return
        if not (self.environment_dir / "Dockerfile").exists():
            raise ValueError(
                "AgentIDPEnvironment needs a task image: [environment] docker_image in task.toml, a "
                "Dockerfile, or a docker-compose.yaml in the environment directory")

    # -- HTTP ---------------------------------------------------------------------------------------

    def _headers(self) -> dict[str, str]:
        if not self._token_file:
            return {}
        token = Path(self._token_file).read_text().strip()
        return {"Authorization": f"Bearer {token}"}

    def _http(self) -> httpx.AsyncClient:
        if self._client is None:
            self._client = httpx.AsyncClient(base_url=self._url, timeout=httpx.Timeout(60.0, read=None))
        return self._client

    async def _call(self, method: str, path: str, *, ok: tuple[int, ...] = (200,), **kwargs: Any) -> httpx.Response:
        resp = await self._http().request(method, path, headers=self._headers(), **kwargs)
        if resp.status_code not in ok:
            try:
                msg = resp.json().get("error", resp.text)
            except ValueError:
                msg = resp.text
            raise SandboxError(f"{method} {path}: {resp.status_code} {msg}")
        return resp

    def _sandbox(self) -> str:
        if self._id is None:
            raise SandboxError("the environment has not started")
        return f"/v1/sandboxes/{self._id}"

    # -- lifecycle ----------------------------------------------------------------------------------

    async def start(self, force_build: bool) -> None:
        if self._docker_mode or force_build:
            await self._start_docker(force_build)
            return
        image = self.task_env_config.docker_image
        body = {"image": image, "env": self._startup_env() or {}, "ttlSeconds": self._ttl}
        resp = await self._create(body)
        if resp.status_code == 400 and resp.json().get("reason") == "DigestRequired":
            # The service runs only images pinned by digest (an Agent Substrate class): pin the tag.
            body["image"] = image = await registry.pin(image)
            resp = await self._create(body)
        if resp.status_code == 400:
            raise SandboxError(f"POST /v1/sandboxes: 400 {resp.json().get('error', resp.text)}")
        self._id = resp.json()["id"]
        self.logger.info(f"Agent-IDP sandbox {self._id} from {image}")
        # The first command waits for the sandbox to start. Harbor expects its log directories,
        # writable by whichever user the agent and verifier run as (as its Kubernetes environment
        # makes them).
        dirs = f"{EnvironmentPaths.agent_dir} {EnvironmentPaths.verifier_dir} {EnvironmentPaths.artifacts_dir}"
        res = await self.exec(f"mkdir -p {dirs} && chmod 777 {dirs}", timeout_sec=int(_CREATE_TIMEOUT))
        if res.return_code != 0:
            raise SandboxError(f"creating Harbor's log directories in sandbox {self._id}: {res.stderr or res.stdout}")
        await self._upload_environment_dir_after_start()

    async def _start_docker(self, force_build: bool) -> None:
        """One Docker sandbox for the trial: the task's services built and started in it."""
        resp = await self._create({"image": self._dind_image, "docker": True, "ttlSeconds": self._ttl})
        if resp.status_code == 400:
            raise SandboxError(f"POST /v1/sandboxes: 400 {resp.json().get('error', resp.text)}")
        self._id = resp.json()["id"]
        self._shell = "sh"
        self.logger.info(f"Agent-IDP Docker sandbox {self._id} from {self._dind_image}")
        # The first command waits for the sandbox (a VM) to start.
        res = await self._sandbox_exec("true", timeout_sec=int(_CREATE_TIMEOUT))
        if res.return_code != 0:
            raise SandboxError(f"starting Docker sandbox {self._id}: {res.stderr or res.stdout}")
        self._compose = DockerSandboxCompose(self)
        await self._compose.start(force_build)
        dirs = f"{EnvironmentPaths.agent_dir} {EnvironmentPaths.verifier_dir} {EnvironmentPaths.artifacts_dir}"
        res = await self.exec(f"mkdir -p {dirs} && chmod 777 {dirs}", user="root")
        if res.return_code != 0:
            raise SandboxError(f"creating Harbor's log directories in the main service: {res.stderr or res.stdout}")

    async def _create(self, body: dict[str, Any]) -> httpx.Response:
        """POST /v1/sandboxes, waiting out 429: a service at maxSandboxes frees a slot when another
        trial's sandbox is deleted (Harbor may run more trials at once than the service allows)."""
        deadline = asyncio.get_running_loop().time() + _CREATE_TIMEOUT
        delay = 2.0
        while True:
            resp = await self._call("POST", "/v1/sandboxes", ok=(201, 400, 429), json=body, timeout=_CREATE_TIMEOUT)
            if resp.status_code != 429 or asyncio.get_running_loop().time() + delay > deadline:
                break
            await asyncio.sleep(delay)
            delay = min(delay * 2, 30.0)
        if resp.status_code == 429:
            raise SandboxError(f"POST /v1/sandboxes: 429 {resp.json().get('error', resp.text)} (still after {_CREATE_TIMEOUT:.0f}s)")
        return resp

    async def stop(self, delete: bool) -> None:
        try:
            if self._compose is not None and self._id is not None:
                await self._compose.stop()
            if self._id is not None and delete:
                await self._call("DELETE", self._sandbox(), ok=(204, 404))
        finally:
            if self._client is not None:
                await self._client.aclose()
                self._client = None

    # -- commands -----------------------------------------------------------------------------------

    async def exec(self, command: str, cwd: str | None = None, env: dict[str, str] | None = None,
                   timeout_sec: int | None = None, user: str | int | None = None) -> ExecResult:
        user = self._resolve_user(user)
        env = self._merge_env(env)
        cwd = cwd or self.task_env_config.workdir
        if self._compose is not None:
            return await self._compose.exec(command, cwd=cwd, env=env, timeout_sec=timeout_sec, user=user)
        return await self._sandbox_exec(command, cwd=cwd, env=env, timeout_sec=timeout_sec, user=user)

    async def _sandbox_exec(self, command: str, cwd: str | None = None, env: dict[str, str] | None = None,
                            timeout_sec: int | None = None, user: str | int | None = None) -> ExecResult:
        """A command in the sandbox itself (in a Docker sandbox, on the Docker host)."""
        # Harbor's commands are bash (`set -o pipefail`, `source`), as its Kubernetes environment runs them.
        command = f"{self._shell} -c {shlex.quote(command)}"
        if user is not None and user not in (0, "root"):
            # The daemon runs as the sandbox's user; a root sandbox (native.user Root) can drop to
            # another, as Harbor's Kubernetes environment does.
            name = f"$(getent passwd {user} | cut -d: -f1)" if isinstance(user, int) else shlex.quote(user)
            command = f"su {name} -s /bin/bash -c {shlex.quote(command)}"
        body: dict[str, Any] = {"command": command, "cwd": cwd or "", "env": env or {}}
        # No timeout from Harbor means none (its own deadlines cancel the call): send the server's
        # maximum, not its 60-second default, which kills an agent's install part-way.
        body["timeoutSeconds"] = int(timeout_sec) if timeout_sec else _MAX_EXEC_SECONDS
        resp = await self._call("POST", f"{self._sandbox()}/exec", json=body,
                                timeout=body["timeoutSeconds"] + 60)
        out = resp.json()
        return ExecResult(stdout=out.get("stdout"), stderr=out.get("stderr"), return_code=int(out.get("exitCode", 1)))

    # -- files --------------------------------------------------------------------------------------

    async def upload_file(self, source_path: Path | str, target_path: str) -> None:
        if self._compose is not None:
            return await self._compose.upload_file(source_path, target_path)
        return await self._sandbox_upload_file(source_path, target_path)

    async def download_file(self, source_path: str, target_path: Path | str) -> None:
        if self._compose is not None:
            return await self._compose.download_file(source_path, target_path)
        return await self._sandbox_download_file(source_path, target_path)

    async def upload_dir(self, source_dir: Path | str, target_dir: str) -> None:
        if self._compose is not None:
            return await self._compose.upload_dir(source_dir, target_dir)
        return await self._sandbox_upload_dir(source_dir, target_dir)

    async def download_dir(self, source_dir: str, target_dir: Path | str) -> None:
        if self._compose is not None:
            return await self._compose.download_dir(source_dir, target_dir)
        return await self._sandbox_download_dir(source_dir, target_dir)

    async def _sandbox_upload_file(self, source_path: Path | str, target_path: str) -> None:
        data = await asyncio.to_thread(Path(source_path).read_bytes)
        await self._call("PUT", f"{self._sandbox()}/files", ok=(204,), params={"path": target_path}, content=data)

    async def _sandbox_download_file(self, source_path: str, target_path: Path | str) -> None:
        resp = await self._call("GET", f"{self._sandbox()}/files", params={"path": source_path})
        target = Path(target_path)
        target.parent.mkdir(parents=True, exist_ok=True)
        await asyncio.to_thread(target.write_bytes, resp.content)

    async def _sandbox_upload_dir(self, source_dir: Path | str, target_dir: str) -> None:
        buf = io.BytesIO()
        # Links followed, and a ConfigMap or Secret mount's own ..data entries left out: mounted
        # task files are symlinks into them.
        with tarfile.open(fileobj=buf, mode="w", dereference=True) as tar:
            tar.add(str(source_dir), arcname=".",
                    filter=lambda ti: None if any(p.startswith("..") for p in Path(ti.name).parts) else ti)
        staged = f"/tmp/agentidp-upload-{os.urandom(6).hex()}.tar"
        await self._call("PUT", f"{self._sandbox()}/files", ok=(204,), params={"path": staged}, content=buf.getvalue())
        res = await self._sandbox_exec(f"mkdir -p {shlex.quote(target_dir)} && tar -xf {staged} -C {shlex.quote(target_dir)}; "
                              f"rc=$?; rm -f {staged}; exit $rc")
        if res.return_code != 0:
            raise SandboxError(f"unpacking into {target_dir}: {res.stderr or res.stdout}")

    async def _sandbox_download_dir(self, source_dir: str, target_dir: Path | str) -> None:
        staged = f"/tmp/agentidp-download-{os.urandom(6).hex()}.tar"
        res = await self._sandbox_exec(f"tar -cf {staged} -C {shlex.quote(source_dir)} .")
        if res.return_code != 0:
            raise SandboxError(f"packing {source_dir}: {res.stderr or res.stdout}")
        try:
            resp = await self._call("GET", f"{self._sandbox()}/files", params={"path": staged})
        finally:
            await self._sandbox_exec(f"rm -f {staged}")
        target = Path(target_dir)
        target.mkdir(parents=True, exist_ok=True)
        with tempfile.TemporaryDirectory() as tmp, tarfile.open(fileobj=io.BytesIO(resp.content)) as tar:
            tar.extractall(tmp, filter="data")
            await asyncio.to_thread(_copy_tree, Path(tmp), target)


def _copy_tree(src: Path, dst: Path) -> None:
    for path in src.rglob("*"):
        rel = path.relative_to(src)
        if path.is_dir():
            (dst / rel).mkdir(parents=True, exist_ok=True)
        else:
            (dst / rel).parent.mkdir(parents=True, exist_ok=True)
            (dst / rel).write_bytes(path.read_bytes())
