"""Bridge: evaluate a ManagedAgent as it runs on the platform, its harness, guardian, guardrails and
memory included.

For each trial, the agent is cloned with one extra tool: an MCP server the runner hosts, whose
tools (`shell`, `read_file`, `write_file`) act in the trial's sandbox through Harbor's environment.
The task's instruction goes to the clone over A2A through the platform's gateway; when its task
ends, Harbor's verifier checks the sandbox, and the clone, its ToolBinding and the binding's Secret
are deleted.

A harness sends no conversation ID on its tool calls, so each trial needs its own clone, and each
clone counts against the tenant's maxAgents: trials run at most as many at once as the quota has
room for.

Configured from the runner's environment:

    AGENTIDP_BRIDGE_AGENT          the ManagedAgent, in the runner's namespace
    AGENTIDP_BRIDGE_SERVICE        the Service that reaches the runner pod's MCP port, as
                                   <service>.<namespace>.svc.cluster.local
    AGENTIDP_BRIDGE_PORT           the MCP port (default 8765)
    AGENTIDP_GATEWAY_URL           the gateway (default the chart's in-cluster Service)
    AGENTIDP_GATEWAY_TOKEN_FILE    a token the gateway accepts (audience agentidp-gateway)
"""

import asyncio
import base64
import json
import os
import secrets
import tempfile
import time
import uuid
from pathlib import Path
from typing import Any

import httpx
from harbor.agents.base import BaseAgent
from harbor.agents.capabilities import AgentCapabilities
from harbor.environments.base import BaseEnvironment
from harbor.models.agent.context import AgentContext

from .replay import _GROUP, Kube, ReplayError

TOOL = "sandbox"
_LABEL = "platform.agentidp.io/bridge-of"
_MAX_OUTPUT = 64 << 10


class BridgeError(Exception):
    pass


# -- the MCP server: one per runner process, each trial known by its bearer token -----------------

_trials: dict[str, BaseEnvironment] = {}
_server: asyncio.Task | None = None


def _environment(headers) -> BaseEnvironment:
    auth = (headers or {}).get("authorization", "")
    env = _trials.get(auth.removeprefix("Bearer ").strip())
    if env is None:
        raise BridgeError("unknown or ended trial")
    return env


def _app():
    from mcp.server.mcpserver import Context, MCPServer
    from mcp.server.transport_security import TransportSecuritySettings
    from starlette.responses import PlainTextResponse

    mcp = MCPServer("agentidp-bridge")

    @mcp.tool(description="Run a shell command in the task's sandbox; returns its exit code and output.")
    async def shell(command: str, ctx: Context, timeout_seconds: int = 600) -> str:
        res = await _environment(ctx.headers).exec(command, timeout_sec=timeout_seconds)
        out = (res.stdout or "") + (res.stderr or "")
        return f"exit code {res.return_code}\n{out[-_MAX_OUTPUT:]}"

    @mcp.tool(description="Read a text file in the task's sandbox.")
    async def read_file(path: str, ctx: Context) -> str:
        env = _environment(ctx.headers)
        with tempfile.TemporaryDirectory() as d:
            await env.download_file(path, Path(d) / "f")
            return (Path(d) / "f").read_text(errors="replace")[:_MAX_OUTPUT]

    @mcp.tool(description="Write a text file in the task's sandbox, making its directory.")
    async def write_file(path: str, content: str, ctx: Context) -> str:
        env = _environment(ctx.headers)
        await env.exec(f"mkdir -p \"$(dirname '{path}')\"")
        with tempfile.TemporaryDirectory() as d:
            (Path(d) / "f").write_text(content)
            await env.upload_file(Path(d) / "f", path)
        return f"wrote {len(content)} characters to {path}"

    app = mcp.streamable_http_app(stateless_http=True, json_response=True, host="0.0.0.0",
                                  transport_security=TransportSecuritySettings(enable_dns_rebinding_protection=False))

    async def gate(scope, receive, send):
        # Every call carries a live trial's token: the clone's ToolBinding Secret holds it.
        if scope["type"] == "http":
            auth = dict(scope.get("headers") or {}).get(b"authorization", b"").decode()
            if auth.removeprefix("Bearer ").strip() not in _trials:
                await PlainTextResponse("unknown or ended trial", status_code=401)(scope, receive, send)
                return
        await app(scope, receive, send)

    return gate


async def _serve(port: int) -> None:
    global _server
    if _server is not None and not _server.done():
        return
    import uvicorn

    server = uvicorn.Server(uvicorn.Config(_app(), host="0.0.0.0", port=port, log_level="warning", lifespan="on"))
    _server = asyncio.create_task(server.serve())
    for _ in range(100):
        if server.started:
            return
        if _server.done():
            raise BridgeError(f"the MCP server did not start on port {port}: {_server.exception()}")
        await asyncio.sleep(0.1)


# -- the agent ------------------------------------------------------------------------------------


def clone(agent: dict, name: str, url: str) -> dict:
    """agent's ManagedAgent as a trial's clone: its spec with the bridge tool added. Pure."""
    spec = json.loads(json.dumps(agent["spec"]))
    spec.pop("placement", None)  # a clone runs here, beside the runner
    spec["tools"] = [t for t in spec.get("tools", []) if t.get("name") != TOOL] + [
        {"name": TOOL, "kind": "Service", "url": url, "toolBindingRef": name + "-" + TOOL}]
    return {"apiVersion": "platform.agentidp.io/v1beta1", "kind": "ManagedAgent",
            "metadata": {"name": name, "namespace": agent["metadata"]["namespace"],
                         "labels": {_LABEL: agent["metadata"]["name"]}},
            "spec": spec}


def reply_text(result: dict) -> str:
    """The text of an A2A message/send result: a Message, or a Task's last message or artifacts."""
    parts: list[dict[str, Any]] = []
    if result.get("kind") == "message" or "parts" in result:
        parts = result.get("parts", [])
    else:
        for art in result.get("artifacts") or []:
            parts += art.get("parts", [])
        msg = (result.get("status") or {}).get("message") or {}
        parts += msg.get("parts", [])
    return "\n".join(p.get("text", "") for p in parts if p.get("kind", "text") == "text")


def check_class(kube: Kube, agent: dict) -> None:
    """Refuses, by name, an agent whose harness cannot call an MCP tool the platform binds."""
    typ = agent["spec"].get("harness", {}).get("type", "")
    try:
        cls = kube.get(f"/apis/platform.agentidp.io/v1beta1/harnessclasses/{typ.lower()}")
    except ReplayError as err:
        if err.status == 403:
            return  # classes are cluster-scoped, beyond a namespace's runner: the clone will show
        cls = {}  # no class of that name (Custom, Declarative): nothing says it calls MCP tools
    if "mcp" not in cls.get("spec", {}).get("capabilities", {}).get("toolProtocols", []):
        raise BridgeError(f"ManagedAgent {agent['metadata']['name']}: harness type {typ!r} declares no MCP tool support "
                          "(HarnessClass capabilities.toolProtocols), so Bridge cannot give it the task's sandbox as a tool")


class BridgeAgent(BaseAgent):
    capabilities = AgentCapabilities()

    @staticmethod
    def name() -> str:
        return "agentidp-bridge"

    def version(self) -> str:
        return "1"

    async def setup(self, environment: BaseEnvironment) -> None:
        await _serve(int(os.environ.get("AGENTIDP_BRIDGE_PORT", "8765")))

    async def run(self, instruction: str, environment: BaseEnvironment, context: AgentContext) -> None:
        target = os.environ["AGENTIDP_BRIDGE_AGENT"]
        service = os.environ["AGENTIDP_BRIDGE_SERVICE"]
        port = int(os.environ.get("AGENTIDP_BRIDGE_PORT", "8765"))
        ns = Path("/var/run/secrets/kubernetes.io/serviceaccount/namespace").read_text().strip()
        kube = Kube()
        agent = await asyncio.to_thread(kube.get, f"{_GROUP}/{ns}/managedagents/{target}")
        await asyncio.to_thread(check_class, kube, agent)
        name = f"{target[:40]}-trial-{secrets.token_hex(3)}"
        token = secrets.token_urlsafe(24)
        _trials[token] = environment
        try:
            await asyncio.to_thread(self._create, kube, ns, agent, name, token, f"http://{service}:{port}/mcp",
                                    service.split(".", 1)[0])
            await self._await_ready(kube, ns, name)
            answer = await self._ask(ns, name, instruction)
            (self.logs_dir / "answer.txt").write_text(answer)
            self.logger.info(f"clone {name} answered: {answer[:200]}")
        finally:
            _trials.pop(token, None)
            for path in (f"{_GROUP}/{ns}/managedagents/{name}", f"{_GROUP}/{ns}/toolbindings/{name}-{TOOL}",
                         f"/api/v1/namespaces/{ns}/secrets/{name}-{TOOL}"):
                await asyncio.to_thread(kube.delete, path)

    @staticmethod
    def _create(kube: Kube, ns: str, agent: dict, name: str, token: str, url: str, service: str) -> None:
        secret = f"{name}-{TOOL}"
        b64 = lambda v: base64.b64encode(v.encode()).decode()  # noqa: E731
        kube.create(f"/api/v1/namespaces/{ns}/secrets", {
            "apiVersion": "v1", "kind": "Secret", "metadata": {"name": secret, "namespace": ns, "labels": {_LABEL: name}},
            "data": {"api-key": b64(token), "authorization": b64("Bearer " + token)}})
        kube.create(f"{_GROUP}/{ns}/toolbindings", {
            "apiVersion": "platform.agentidp.io/v1beta1", "kind": "ToolBinding",
            "metadata": {"name": secret, "namespace": ns, "labels": {_LABEL: name}},
            "spec": {"agentRef": name, "toolRef": {"kind": "Service", "name": service}, "credentialSource": "secret",
                     "secretRef": secret}})
        kube.create(f"{_GROUP}/{ns}/managedagents", clone(agent, name, url))

    @staticmethod
    async def _await_ready(kube: Kube, ns: str, name: str, wait: float = 900) -> None:
        deadline = time.monotonic() + wait
        while True:
            ma = await asyncio.to_thread(kube.get, f"{_GROUP}/{ns}/managedagents/{name}")
            binding = await asyncio.to_thread(kube.get, f"{_GROUP}/{ns}/toolbindings/{name}-{TOOL}")
            conds = {c["type"]: c for c in ma.get("status", {}).get("conditions", [])}
            tb = {c["type"]: c["status"] for c in binding.get("status", {}).get("conditions", [])}
            if conds.get("Ready", {}).get("status") == "True" and tb.get("Bound") == "True":
                return
            if time.monotonic() > deadline:
                raise BridgeError(f"clone {name} was not Ready within {wait:.0f}s: "
                                  + "; ".join(f"{t}={c['status']} {c.get('message', '')}" for t, c in conds.items() if c["status"] != "True"))
            await asyncio.sleep(3)

    async def _ask(self, ns: str, name: str, instruction: str) -> str:
        gateway = os.environ.get("AGENTIDP_GATEWAY_URL", "http://agentidp-gateway.agentidp-system.svc.cluster.local").rstrip("/")
        token = Path(os.environ["AGENTIDP_GATEWAY_TOKEN_FILE"]).read_text().strip()
        body = {"jsonrpc": "2.0", "id": "1", "method": "message/send", "params": {
            "configuration": {"blocking": True},
            "message": {"kind": "message", "role": "user", "messageId": str(uuid.uuid4()),
                        "parts": [{"kind": "text", "text": instruction}]}}}
        headers = {"Authorization": f"Bearer {token}", "A2A-Version": "1.0", "Content-Type": "application/json"}
        async with httpx.AsyncClient(timeout=httpx.Timeout(60, read=3600)) as client:
            # The route is the clone's: the gateway admits it a little after the agent is Ready.
            for attempt in range(40):
                resp = await client.post(f"{gateway}/a2a/{ns}/{name}/", json=body, headers=headers)
                if resp.status_code not in (404, 502, 503):
                    break
                await asyncio.sleep(3)
            if resp.status_code != 200:
                raise BridgeError(f"A2A message/send to {name}: {resp.status_code} {resp.text[:300]}")
            out = resp.json()
        if "error" in out:
            raise BridgeError(f"A2A message/send to {name}: {out['error']}")
        return reply_text(out.get("result") or {})


__all__ = ["BridgeAgent", "BridgeError", "ReplayError", "clone", "reply_text"]
