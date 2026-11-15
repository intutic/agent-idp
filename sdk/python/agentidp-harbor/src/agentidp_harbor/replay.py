"""Replay: evaluate a ManagedAgent whose harness wraps a coding CLI that Harbor installs.

Harbor runs the same CLI as one of its installed agents, inside each trial's sandbox, with the
ManagedAgent's model (through the platform's gateway, on a virtual key minted for the run with a
budget), its system message (prepended to each task's instruction) and its MCP tools that have a
URL. The agent's own harness container, guardian, guardrails, approvals and memory are not
exercised: the result measures the CLI, the model and the instructions, nothing the platform
wraps around them.

The key comes from a run identity: an External ManagedAgent with the agent's model and
guardrails.costCeilingUSD as the run's budget, which the platform keys and meters like any
External agent, and which the run deletes at the end (revoking the key).
"""

import base64
import json
import os
import secrets
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

import httpx

# HarnessClass name (lower case) -> (Harbor agent, the API format it speaks to the gateway, whether
# it appends /v1 to its base URL itself, as Claude Code and Goose do).
# OpenHands replays as Harbor's openhands-sdk agent, the SDK the platform's OpenHands harness runs
# (openhands-ai 1.x no longer ships the CLI Harbor's "openhands" agent drives).
AGENTS: dict[str, tuple[str, str | None, bool]] = {
    "claudecode": ("claude-code", "anthropic_messages", True),
    "codex": ("codex", "openai_responses", False),
    "aider": ("aider", "openai_chat_completions", False),
    "goose": ("goose", "openai_chat_completions", True),
    # OpenCode's own openai provider calls the Responses API; a format override swaps it for a
    # chat-only package and breaks it.
    "opencode": ("opencode", None, False),
    "openhands": ("openhands-sdk", "openai_chat_completions", False),
    "qwencode": ("qwen-coder", "openai_chat_completions", False),
    "pi": ("pi", "openai_chat_completions", False),
}

_GROUP = "/apis/platform.agentidp.io/v1beta1/namespaces"
_RUN_LABEL = "platform.agentidp.io/replay-of"


class ReplayError(Exception):
    def __init__(self, msg: str, status: int = 0):
        super().__init__(msg)
        self.status = status


@dataclass
class Replay:
    args: list[str]
    env: dict[str, str]
    files: dict[str, str] = field(default_factory=dict)  # file name -> content, written to the work dir
    notes: list[str] = field(default_factory=list)


def plan(agent: dict, access: dict, key: str, tool_auth: dict[str, str]) -> Replay:
    """The Harbor arguments that replay agent, given its run's model access and key, and each
    bound tool's Authorization header by tool name. Pure: no I/O."""
    name = agent["metadata"]["name"]
    harness = agent["spec"].get("harness", {})
    cls = harness.get("type", "").lower()
    if cls not in AGENTS:
        raise ReplayError(
            f"ManagedAgent {name}: harness type {harness.get('type')!r} is not a CLI Harbor installs; "
            f"Replay covers {', '.join(sorted(AGENTS))}")
    harbor_agent, api_format, adds_v1 = AGENTS[cls]
    provider = "anthropic" if (api_format or "").startswith("anthropic") else "openai"
    # Harbor's own flags carry the endpoint, key and format to each agent's own variables.
    base = access["baseURL"].rstrip("/")
    if adds_v1 and base.endswith("/v1"):
        base = base[: -len("/v1")]
    replay = Replay(args=["-a", harbor_agent, "-m", f"{provider}/{access['model']}", "--base-url", base,
                          "--api-key-name", "AGENTIDP_REPLAY_KEY"], env={"AGENTIDP_REPLAY_KEY": key})
    if api_format:
        replay.args += ["--api-format", api_format]
    if system := harness.get("systemMessage"):
        replay.files["prompt.j2"] = system.replace("{", "{{ '{' }}") + "\n\n{{ instruction }}\n"
        replay.args += ["--ak", "prompt_template_path={workdir}/prompt.j2"]
    servers = {}
    for tool in agent["spec"].get("tools", []):
        if not tool.get("url") or tool.get("kind") == "UTCP":
            replay.notes.append(f"tool {tool['name']} ({tool.get('kind')}) has no MCP URL to replay; left out")
            continue
        entry: dict[str, Any] = {"type": "http", "url": tool["url"]}
        if header := tool_auth.get(tool["name"]):
            entry["headers"] = {"Authorization": header}
        servers[tool["name"]] = entry
    if servers:
        replay.files["mcp.json"] = json.dumps({"mcpServers": servers})
        replay.args += ["--mcp-config", "{workdir}/mcp.json"]
    return replay


class Kube:
    """The few Kubernetes calls Replay makes, with the pod's ServiceAccount token."""

    def __init__(self, base: str | None = None, token_file: str | None = None, ca: str | None = None):
        sa = "/var/run/secrets/kubernetes.io/serviceaccount"
        base = base or f"https://{os.environ['KUBERNETES_SERVICE_HOST']}:{os.environ['KUBERNETES_SERVICE_PORT']}"
        token = Path(token_file or f"{sa}/token").read_text().strip()
        self.http = httpx.Client(base_url=base, headers={"Authorization": f"Bearer {token}"},
                                 verify=ca or f"{sa}/ca.crt", timeout=30)

    def get(self, path: str) -> dict:
        r = self.http.get(path)
        if r.status_code != 200:
            raise ReplayError(f"GET {path}: {r.status_code} {r.text[:300]}", r.status_code)
        return r.json()

    def create(self, path: str, obj: dict) -> dict:
        r = self.http.post(path, json=obj)
        if r.status_code not in (200, 201):
            raise ReplayError(f"POST {path}: {r.status_code} {r.text[:300]}")
        return r.json()

    def delete(self, path: str) -> None:
        self.http.delete(path)


def _secret(kube: Kube, ns: str, name: str, key: str) -> str:
    data = kube.get(f"/api/v1/namespaces/{ns}/secrets/{name}").get("data", {})
    if key not in data:
        raise ReplayError(f"Secret {ns}/{name} has no {key!r} key")
    return base64.b64decode(data[key]).decode()


def _tool_auth(kube: Kube, ns: str, agent: dict) -> dict[str, str]:
    auth = {}
    for tool in agent["spec"].get("tools", []):
        if not (ref := tool.get("toolBindingRef")):
            continue
        tb = kube.get(f"{_GROUP}/{ns}/toolbindings/{ref}")["spec"]
        if tb.get("credentialSource", "secret") == "secret" and tb.get("secretRef"):
            auth[tool["name"]] = "Bearer " + _secret(kube, ns, tb["secretRef"], "api-key")
    return auth


def prepare(kube: Kube, ns: str, name: str, budget_usd: str, workdir: Path,
            wait_seconds: float = 300) -> tuple[Replay, str]:
    """Creates the run identity, waits for its key and returns the replay and the identity's name
    (for cleanup)."""
    agent = kube.get(f"{_GROUP}/{ns}/managedagents/{name}")
    model = agent["spec"].get("model") or {}
    if not model.get("backend"):
        raise ReplayError(f"ManagedAgent {name} names no model (spec.model): nothing to replay it on")
    run = f"{name[:40]}-replay-{secrets.token_hex(3)}"
    kube.create(f"{_GROUP}/{ns}/managedagents", {
        "apiVersion": "platform.agentidp.io/v1beta1", "kind": "ManagedAgent",
        "metadata": {"name": run, "namespace": ns, "labels": {_RUN_LABEL: name}},
        "spec": {"tenantRef": agent["spec"].get("tenantRef"),
                 "harness": {"type": "External", "external": {"url": "https://replay.invalid/"}},
                 "model": model, "guardrails": {"costCeilingUSD": budget_usd}},
    })
    try:
        deadline = time.monotonic() + wait_seconds
        while (access := kube.get(f"{_GROUP}/{ns}/managedagents/{run}").get("status", {}).get("modelAccess")) is None \
                or not access.get("model"):
            if time.monotonic() > deadline:
                raise ReplayError(f"run identity {run} got no model key within {wait_seconds:.0f}s (status.modelAccess)")
            time.sleep(2)
        key = _secret(kube, ns, access["apiKeySecret"], "api-key")
        replay = plan(agent, access, key, _tool_auth(kube, ns, agent))
    except BaseException:
        cleanup(kube, ns, run)
        raise
    for fname, content in replay.files.items():
        (workdir / fname).write_text(content)
    replay.args = [a.replace("{workdir}", str(workdir)) for a in replay.args]
    return replay, run


def cleanup(kube: Kube, ns: str, run: str) -> None:
    """Deletes the run identity; the platform revokes its key."""
    kube.delete(f"{_GROUP}/{ns}/managedagents/{run}")
