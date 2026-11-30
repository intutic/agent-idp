"""Harbor's compose tasks and image builds in an Agent-IDP Docker sandbox.

A task with a ``docker-compose.yaml``, or with a Dockerfile and no prebuilt ``docker_image``, runs
in one Docker sandbox (a Native service with ``native.docker``, on a Kata class): a VM whose
container is privileged inside it and runs its own Docker daemon. The task's services are built
and started there with ``docker compose``, as Harbor's GKE, Daytona and Modal environments do on
their Docker-in-Docker hosts; this class supplies the host primitives over the sandbox API and
reuses Harbor's compose templates and operations (``DinDComposeOps``).
"""

from __future__ import annotations

import asyncio
import shlex
import tempfile
from pathlib import Path
from typing import TYPE_CHECKING, Any

from harbor.environments.base import ExecResult
from harbor.models.trial.config import ResourceMode
from harbor.environments.dind_compose import DinDComposeOps
from harbor.environments.docker import (
    COMPOSE_BUILD_PATH,
    COMPOSE_NO_NETWORK_PATH,
    COMPOSE_PREBUILT_PATH,
    ENV_COMPOSE_NAME,
    RESOURCES_COMPOSE_NAME,
    write_resources_compose_file,
)
from harbor.environments.docker.compose_env import ComposeInfraEnvVars, merge_compose_env
from harbor.environments.docker.docker import _sanitize_docker_image_name
from harbor.utils.env import resolve_env_vars

if TYPE_CHECKING:
    from .environment import AgentIDPEnvironment

# The Docker daemon of the sandbox: the dind image's own entrypoint, in a session of its own with
# its output in a file, so the exec daemon does not wait for it (it waits for a command's output
# to close) and it outlives the command that started it.
_START_DOCKERD = ("setsid sh -c 'DOCKER_TLS_CERTDIR= exec dockerd-entrypoint.sh dockerd "
                  ">/var/log/dockerd.log 2>&1' </dev/null >/dev/null 2>&1 &")


class DockerSandboxCompose(DinDComposeOps):
    """Compose operations for one trial, on its Docker sandbox."""

    _COMPOSE_DIR = "/harbor/compose"
    _ENVIRONMENT_DIR = "/harbor/environment"
    _DOCKER_DAEMON_TIMEOUT_SEC = 120
    _COMPOSE_UP_TIMEOUT_SEC = 300
    _MAIN_CONTAINER_TIMEOUT_SEC = 120
    # Each hop crosses the sandbox API, then docker compose cp: slower than a local socket.
    _CP_FILE_TIMEOUT_SEC = 120
    _CP_DIR_TIMEOUT_SEC = 600

    def __init__(self, env: "AgentIDPEnvironment"):
        self._env = env
        self._use_prebuilt = False
        self._resolved_task_env: dict[str, str] = (
            resolve_env_vars(env.task_env_config.env) if env.task_env_config.env else {})

    # -- DinDComposeOps primitives ----------------------------------------------------------------

    async def _host_exec(self, command: str, timeout_sec: int | None = None) -> ExecResult:
        return await self._env._sandbox_exec(command, timeout_sec=timeout_sec)

    async def _stage_file_to_host(self, source_path: Path | str, host_path: str) -> None:
        await self._env._sandbox_upload_file(source_path, host_path)

    async def _stage_dir_to_host(self, source_dir: Path | str, host_dir: str) -> None:
        await self._env._sandbox_upload_dir(source_dir, host_dir)

    async def _fetch_file_from_host(self, host_path: str, target_path: Path | str) -> None:
        await self._env._sandbox_download_file(host_path, target_path)

    async def _fetch_dir_from_host(self, host_dir: str, target_dir: Path | str) -> None:
        await self._env._sandbox_download_dir(host_dir, target_dir)

    async def _compose_exec(self, subcommand: list[str], timeout_sec: int | None = None) -> ExecResult:
        env = self._compose_env_vars()
        prefix = " ".join(f"{k}={shlex.quote(v)}" for k, v in env.items())
        command = shlex.join(["docker", "compose", "-p", self._project_name, "--project-directory",
                              self._ENVIRONMENT_DIR, *self._compose_file_flags(), *subcommand])
        return await self._host_exec(f"{prefix} {command}" if prefix else command, timeout_sec=timeout_sec)

    # -- compose plumbing, as Harbor's GKE environment does it -------------------------------------

    @property
    def _project_name(self) -> str:
        return self._env.session_id.lower().replace(".", "-").replace("_", "-")

    def _compose_env_vars(self) -> dict[str, str]:
        env = self._env
        infra = ComposeInfraEnvVars(
            main_image_name=_sanitize_docker_image_name(f"hb__{env.environment_name}"),
            context_dir=self._ENVIRONMENT_DIR,
            prebuilt_image_name=env.task_env_config.docker_image if self._use_prebuilt else None,
            cpus=env._effective_cpus,
            memory=f"{mb}M" if (mb := env._effective_memory_mb) else None,
        ).to_env_dict()
        user_env = dict(self._resolved_task_env)
        if env._persistent_env:
            user_env.update(env._persistent_env)
        return merge_compose_env(user_env=user_env, infra_env=infra, logger=env.logger)

    def _compose_file_flags(self) -> list[str]:
        files = [f"{self._COMPOSE_DIR}/{RESOURCES_COMPOSE_NAME}",
                 f"{self._COMPOSE_DIR}/{'docker-compose-prebuilt.yaml' if self._use_prebuilt else 'docker-compose-build.yaml'}"]
        if (self._env.environment_dir / "docker-compose.yaml").exists():
            files.append(f"{self._ENVIRONMENT_DIR}/docker-compose.yaml")
        files += [f"{self._COMPOSE_DIR}/docker-compose-extra-{i}.yaml"
                  for i, _ in enumerate(self._env.extra_docker_compose_paths)]
        files.append(f"{self._COMPOSE_DIR}/{ENV_COMPOSE_NAME}")
        if self._env._network_disabled:
            files.append(f"{self._COMPOSE_DIR}/docker-compose-no-network.yaml")
        return [flag for path in files for flag in ("-f", path)]

    # -- lifecycle ---------------------------------------------------------------------------------

    async def start(self, force_build: bool) -> None:
        env = self._env
        res = await self._host_exec(_START_DOCKERD, timeout_sec=60)
        if res.return_code != 0:
            raise RuntimeError(f"starting the sandbox's Docker daemon: {res.stderr or res.stdout}")
        await self._wait_for_docker_daemon()

        for path in (COMPOSE_BUILD_PATH, COMPOSE_PREBUILT_PATH, COMPOSE_NO_NETWORK_PATH):
            await self._stage_file_to_host(path, f"{self._COMPOSE_DIR}/{path.name}")
        with tempfile.TemporaryDirectory() as tmp:
            local = Path(tmp) / RESOURCES_COMPOSE_NAME
            # As Harbor's GKE environment: a hard limit on main only when the task's policy sets one.
            write_resources_compose_file(
                local,
                cpu_request=env._resource_request_value("cpu", auto_mode=ResourceMode.REQUEST),
                cpu_limit=env._resource_limit_value("cpu", auto_mode=ResourceMode.REQUEST),
                memory_request_mb=env._resource_request_value("memory", auto_mode=ResourceMode.REQUEST),
                memory_limit_mb=env._resource_limit_value("memory", auto_mode=ResourceMode.REQUEST))
            await self._stage_file_to_host(local, f"{self._COMPOSE_DIR}/{RESOURCES_COMPOSE_NAME}")
        await self._stage_env_compose_file(self._COMPOSE_DIR)
        for i, source in enumerate(env.extra_docker_compose_paths):
            await self._stage_file_to_host(source, f"{self._COMPOSE_DIR}/docker-compose-extra-{i}.yaml")
        await self._stage_dir_to_host(env.environment_dir, self._ENVIRONMENT_DIR)

        self._use_prebuilt = not force_build and bool(env.task_env_config.docker_image)
        res = await self._compose_exec(["build"], timeout_sec=round(env.task_env_config.build_timeout_sec))
        if res.return_code != 0:
            raise RuntimeError(f"docker compose build failed: {res.stdout} {res.stderr}")
        res = await self._compose_exec(["up", "-d"], timeout_sec=self._COMPOSE_UP_TIMEOUT_SEC)
        if res.return_code != 0:
            raise RuntimeError(f"docker compose up failed: {res.stdout} {res.stderr}")
        await self._wait_for_main_container()

    async def stop(self) -> None:
        try:
            await self._compose_exec(["down", "--remove-orphans"], timeout_sec=60)
        except Exception as e:  # noqa: BLE001 — the sandbox goes with its stack anyway
            self._env.logger.warning(f"docker compose down failed: {e}")

    async def _wait_for_docker_daemon(self) -> None:
        last = ""
        for _ in range(self._DOCKER_DAEMON_TIMEOUT_SEC // 2):
            res = await self._host_exec("docker info >/dev/null", timeout_sec=10)
            if res.return_code == 0:
                return
            last = (res.stdout or "") + (res.stderr or "")
            await asyncio.sleep(2)
        log = await self._host_exec("tail -20 /var/log/dockerd.log", timeout_sec=10)
        raise RuntimeError(f"the sandbox's Docker daemon is not up after {self._DOCKER_DAEMON_TIMEOUT_SEC}s: "
                           f"{last} {log.stdout or ''}")

    async def _wait_for_main_container(self) -> None:
        for _ in range(self._MAIN_CONTAINER_TIMEOUT_SEC // 2):
            res = await self._compose_exec(["exec", "-T", "main", "true"], timeout_sec=10)
            if res.return_code == 0:
                return
            await asyncio.sleep(2)
        raise RuntimeError(f"the main service is not running after {self._MAIN_CONTAINER_TIMEOUT_SEC}s")
