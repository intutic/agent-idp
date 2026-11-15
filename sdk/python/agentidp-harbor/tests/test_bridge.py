import json

import httpx

from agentidp_harbor import bridge
from harbor.environments.base import ExecResult


def test_clone_adds_the_bridge_tool_and_drops_placement():
    agent = {"metadata": {"name": "helper", "namespace": "team-a"},
             "spec": {"harness": {"type": "AutoGen"}, "placement": {"clusters": ["x"]},
                      "tools": [{"name": "search", "kind": "Service", "url": "http://s/mcp"}]}}
    c = bridge.clone(agent, "helper-trial-ab12cd", "http://harbor-bridge.team-a.svc.cluster.local:8765/mcp")
    assert c["metadata"] == {"name": "helper-trial-ab12cd", "namespace": "team-a",
                             "labels": {"platform.agentidp.io/bridge-of": "helper"}}
    assert "placement" not in c["spec"] and agent["spec"]["placement"], "the original is not changed"
    assert c["spec"]["tools"][-1] == {"name": "sandbox", "kind": "Service", "toolBindingRef": "helper-trial-ab12cd-sandbox",
                                      "url": "http://harbor-bridge.team-a.svc.cluster.local:8765/mcp"}


def test_reply_text_reads_a_message_or_a_task():
    assert bridge.reply_text({"kind": "message", "parts": [{"kind": "text", "text": "done"}]}) == "done"
    task = {"kind": "task", "artifacts": [{"parts": [{"kind": "text", "text": "a"}]}],
            "status": {"state": "completed", "message": {"parts": [{"kind": "text", "text": "b"}]}}}
    assert bridge.reply_text(task) == "a\nb"


class Env:
    def __init__(self):
        self.commands = []

    async def exec(self, command, timeout_sec=None, **_):
        self.commands.append(command)
        return ExecResult(stdout="hi\n", stderr="", return_code=0)


async def test_the_mcp_server_serves_a_live_trial_and_refuses_others():
    env = Env()
    bridge._trials["t0k"] = env
    try:
        app = bridge._app()
        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(transport=transport, base_url="http://runner") as client:
            hdr = {"Accept": "application/json, text/event-stream", "Content-Type": "application/json"}
            r = await client.post("/mcp", headers=hdr | {"Authorization": "Bearer nope"}, json={})
            assert r.status_code == 401
            call = {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                    "params": {"name": "shell", "arguments": {"command": "echo hi"}}}
            # The streamable app needs its lifespan for the session manager; run it around the call.
            async with _lifespan(app):
                init = {"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": {
                    "protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "t", "version": "1"}}}
                r = await client.post("/mcp", headers=hdr | {"Authorization": "Bearer t0k"}, json=init)
                assert r.status_code == 200, r.text
                r = await client.post("/mcp", headers=hdr | {"Authorization": "Bearer t0k", "MCP-Protocol-Version": "2025-06-18"}, json=call)
                assert r.status_code == 200, r.text
                assert "exit code 0" in json.dumps(r.json()) and env.commands == ["echo hi"]
    finally:
        bridge._trials.clear()


class _lifespan:
    def __init__(self, app):
        self.app, self.events = app, None

    async def __aenter__(self):
        import asyncio
        self.queue, self.sent = asyncio.Queue(), asyncio.Queue()
        self.task = asyncio.create_task(self.app({"type": "lifespan", "asgi": {"version": "3.0"}}, self.queue.get, self.sent.put))
        await self.queue.put({"type": "lifespan.startup"})
        assert (await self.sent.get())["type"] == "lifespan.startup.complete"

    async def __aexit__(self, *exc):
        await self.queue.put({"type": "lifespan.shutdown"})
        await self.sent.get()
        await self.task


def test_a_class_without_mcp_is_refused_by_name():
    import pytest

    class K:
        def get(self, path):
            return {"spec": {"capabilities": {"toolProtocols": ["utcp"]}}}
    with pytest.raises(bridge.BridgeError, match="declares no MCP tool support"):
        bridge.check_class(K(), {"metadata": {"name": "a"}, "spec": {"harness": {"type": "Custom"}}})
    ok = type("K", (), {"get": lambda self, p: {"spec": {"capabilities": {"toolProtocols": ["mcp"]}}}})()
    bridge.check_class(ok, {"metadata": {"name": "a"}, "spec": {"harness": {"type": "AutoGen"}}})


def test_a_class_the_runner_cannot_read_is_not_refused():
    from agentidp_harbor.replay import ReplayError

    class K:
        def get(self, path):
            raise ReplayError("forbidden", 403)
    bridge.check_class(K(), {"metadata": {"name": "a"}, "spec": {"harness": {"type": "AutoGen"}}})
