"""Tests for harness-anthropicmanaged's adapter: its agent spec and helpers, and turns against a
fake Managed Agents client (the SDK's shape): text, a custom tool call, a paused call the caller
decides, a failed session, a cancel, and the ids kept in the workspace across restarts."""

import os
import queue
import tempfile
import threading
import time
import types
import unittest

_TMP = tempfile.TemporaryDirectory()
os.environ["AGENTIDP_WORKSPACE"] = os.path.join(_TMP.name, "ws")
os.environ.setdefault("AGENTIDP_MODEL_BASE_URL", "https://api.anthropic.com/v1")
os.environ.setdefault("AGENTIDP_MODEL_NAME", "claude-opus-5-5")
os.environ["ARC_MODEL_PROXY_PORT"] = "0"
os.environ["ARC_LOCAL_MCP_PORT"] = "0"

import arc_shim  # noqa: E402
import main  # noqa: E402

ns = types.SimpleNamespace


def text(t):
    return [ns(type="text", text=t)]


def idle(reason, **details):
    return ns(type="session.status_idle", stop_reason=ns(type=reason), stop_details=ns(**details) if details else None)


class FakeClient:
    """The SDK's client.beta, as the adapter uses it. A session's agent answers a user.message
    by the script for its text: "tool" calls the echo custom tool, "ask" pauses a bash call for
    confirmation, "fail" ends with an error, "slow" waits for an interrupt; anything else is
    echoed."""

    def __init__(self):
        self.calls, self.sent, self.queues, self.seq, self.headers = [], [], {}, 0, []
        self.beta = ns(agents=ns(create=self._agent_create, update=self._agent_update),
                       environments=ns(create=lambda **kw: self._made("environment", kw)),
                       sessions=ns(create=self._session_create, events=ns(send=self._send, stream=self._stream)))

    def with_options(self, default_headers):
        self.headers.append(dict(default_headers))
        return self

    def _id(self, prefix):
        self.seq += 1
        return f"{prefix}_{self.seq}"

    def _made(self, kind, kw):
        self.calls.append((kind, kw))
        return ns(id=self._id(kind))

    def _agent_create(self, **kw):
        self.calls.append(("agent.create", kw))
        return ns(id=self._id("agent"), version=1)

    def _agent_update(self, agent_id, version, **kw):
        self.calls.append(("agent.update", {"id": agent_id, "version": version, **kw}))
        return ns(id=agent_id, version=version + 1)

    def _session_create(self, **kw):
        made = self._made("session", kw)
        self.queues[made.id] = queue.Queue()
        return made

    def _stream(self, session_id):
        q = self.queues[session_id]

        class Stream:
            def __enter__(self):
                return iter(q.get, None)

            def __exit__(self, *exc):
                return False
        return Stream()

    def _send(self, session_id, events):
        q = self.queues[session_id]
        for e in events:
            self.sent.append((session_id, e))
            kind = e["type"]
            if kind == "user.message":
                said = e["content"][0]["text"]
                last = said.rsplit("\n", 1)[-1]
                if last == "tool":
                    q.put(ns(type="agent.custom_tool_use", id="sevt_tool", name="agentidp_echo", input={"text": "tool"}))
                    q.put(idle("requires_action"))
                elif last == "ask":
                    q.put(ns(type="agent.tool_use", id="sevt_ask", name="bash", input={"command": "ls"}, evaluated_permission="ask"))
                    q.put(idle("requires_action"))
                elif last == "fail":
                    q.put(ns(type="session.error", error=ns(message="model overloaded")))
                    q.put(idle("retries_exhausted"))
                elif last == "refuse":
                    q.put(idle("refusal", category="cyber", explanation="declined"))
                elif last != "slow":
                    q.put(ns(type="agent.message", content=text("echo: " + said)))
                    q.put(idle("end_turn"))
            elif kind == "user.custom_tool_result":
                q.put(ns(type="agent.message", content=text("result: " + e["content"][0]["text"])))
                q.put(idle("end_turn"))
            elif kind == "user.tool_confirmation":
                q.put(ns(type="agent.tool_result", content=text(e["result"])))
                q.put(ns(type="agent.message", content=text("confirmed: " + e["result"])))
                q.put(idle("end_turn"))
            elif kind == "user.interrupt":
                q.put(idle("end_turn"))


ECHO = arc_shim.BoundTool(name="agentidp_echo", description="Echoes its text.",
                          parameters={"type": "object", "properties": {"text": {"type": "string"}}},
                          call=lambda args: "echoed " + args["text"])


def adapter(client, tools=()):
    a = main.AnthropicManagedAdapter.__new__(main.AnthropicManagedAdapter)
    arc_shim.Adapter.__init__(a, arc_shim.Runtime.from_env(main.SYSTEM_MESSAGE))
    a.client = client
    a.state = main.State(main.WORKSPACE / ".arc" / "anthropic-managed" / "state.json")
    a._conversation_locks = {}
    a._tools = list(tools)
    return a


def run(a, prompt, history=(), context="ctx", task=None):
    original = arc_shim.turn_tools
    arc_shim.turn_tools = lambda rt: a._tools
    arc_shim._current.task = task
    try:
        events = list(a.reply_stream(prompt, list(history), "s1", context))
    finally:
        arc_shim.turn_tools = original
        arc_shim._current.task = None
    return events, "".join(e.text for e in events if e.kind == "text")


class HelpersTest(unittest.TestCase):
    def test_the_api_base_is_the_openai_base_without_v1(self):
        self.assertEqual(main.api_base("https://api.anthropic.com/v1"), "https://api.anthropic.com")
        self.assertEqual(main.api_base("http://mockllm:8000/v1"), "http://mockllm:8000")
        self.assertEqual(main.api_base(""), "https://api.anthropic.com")

    def test_the_agent_carries_the_bound_tools_as_custom_tools(self):
        spec = main.agent_spec("m", "sys", [ECHO])
        self.assertEqual((spec["model"], spec["system"]), ("m", "sys"))
        toolset, custom = spec["tools"]
        self.assertEqual(toolset["type"], "agent_toolset_20260401")
        self.assertEqual({c["name"]: c["enabled"] for c in toolset["configs"]}, {"web_fetch": False, "web_search": False})
        self.assertEqual((custom["type"], custom["name"], custom["input_schema"]), ("custom", "agentidp_echo", ECHO.parameters))
        self.assertNotEqual(main.fingerprint(spec), main.fingerprint(main.agent_spec("m", "sys", [])))

    def test_a_new_sessions_first_message_carries_the_conversation(self):
        self.assertEqual(main.first_message("q", []), "q")
        msg = main.first_message("q", [{"role": "user", "content": "a"}, {"role": "agent", "content": "b"}])
        self.assertTrue(msg.endswith("User: a\nAssistant: b\n\nq"), msg)

    def test_a_verdict_allows_only_an_approval(self):
        self.assertTrue(main.verdict([{"kind": "data", "data": {"agentidp.input": {"verdict": "approve"}}}]))
        self.assertTrue(main.verdict([{"kind": "text", "text": "Yes"}]))
        self.assertFalse(main.verdict([{"kind": "data", "data": {"verdict": "deny"}}]))
        self.assertFalse(main.verdict(None))


class TurnTest(unittest.TestCase):
    def setUp(self):
        state = main.WORKSPACE / ".arc" / "anthropic-managed" / "state.json"
        if state.exists():
            state.unlink()

    def test_a_turn_is_the_agents_messages_and_the_ids_outlive_a_restart(self):
        client = FakeClient()
        _, out = run(adapter(client), "hi")
        self.assertEqual(out, "echo: hi")
        _, out = run(adapter(client), "again")  # a restarted sandbox: the same agent and session
        self.assertEqual(out, "echo: again")
        kinds = [k for k, _ in client.calls]
        self.assertEqual(kinds, ["agent.create", "environment", "session"])
        session = client.calls[2][1]
        self.assertEqual(session["agent"]["type"], "agent")
        # Each turn's calls carry its session (ARC-11): the gateway meters by it.
        self.assertEqual(client.headers, [{arc_shim.SESSION_HEADER: "s1"}] * 2)

    def test_a_custom_tool_call_runs_the_bound_tool(self):
        client = FakeClient()
        _, out = run(adapter(client, [ECHO]), "tool")
        self.assertEqual(out, "result: echoed tool")
        (result,) = [e for _, e in client.sent if e["type"] == "user.custom_tool_result"]
        self.assertEqual((result["custom_tool_use_id"], result["is_error"]), ("sevt_tool", False))

    def test_a_failing_tool_is_an_error_result_not_a_failed_turn(self):
        def boom(_):
            raise RuntimeError("tool down")
        client = FakeClient()
        _, out = run(adapter(client, [arc_shim.BoundTool("agentidp_echo", "", {}, boom)]), "tool")
        self.assertEqual(out, "result: error: tool down")
        (result,) = [e for _, e in client.sent if e["type"] == "user.custom_tool_result"]
        self.assertTrue(result["is_error"])

    def test_a_paused_call_asks_the_caller(self):
        client = FakeClient()
        task = arc_shim.Task("t-ask", "ctx", "s1", "ask", "m")

        def approve():
            while task.state != "input-required":
                time.sleep(0.01)
            task.answer([{"kind": "data", "data": {"agentidp.input": {"verdict": "approve"}}}])
        threading.Thread(target=approve, daemon=True).start()
        events, out = run(adapter(client), "ask", task=task)
        self.assertEqual(out, "confirmed: allow")
        self.assertIn(("tool-use", "bash"), [(e.kind, e.text) for e in events])
        (confirm,) = [e for _, e in client.sent if e["type"] == "user.tool_confirmation"]
        self.assertEqual((confirm["tool_use_id"], confirm["result"]), ("sevt_ask", "allow"))

    def test_a_paused_call_with_no_one_to_ask_is_denied(self):
        client = FakeClient()
        _, out = run(adapter(client), "ask")
        self.assertEqual(out, "confirmed: deny")

    def test_a_session_that_gives_up_fails_the_turn_with_its_error(self):
        with self.assertRaisesRegex(RuntimeError, "retries_exhausted.*model overloaded"):
            run(adapter(FakeClient()), "fail")
        with self.assertRaisesRegex(RuntimeError, "refusal.*cyber: declined"):
            run(adapter(FakeClient()), "refuse", context="ctx-refuse")

    def test_a_cancel_interrupts_the_session(self):
        client = FakeClient()
        task = arc_shim.Task("t-cancel", "ctx", "s1", "slow", "m")
        threading.Timer(0.2, task.cancel).start()
        with self.assertRaises(arc_shim.Canceled):
            run(adapter(client), "slow", task=task)
        self.assertIn("user.interrupt", [e["type"] for _, e in client.sent])

    def test_new_tools_update_the_agent_and_open_a_session_with_the_conversation(self):
        client = FakeClient()
        run(adapter(client), "hi")
        _, out = run(adapter(client, [ECHO]), "next", history=[{"role": "user", "content": "hi"}, {"role": "agent", "content": "echo: hi"}])
        kinds = [k for k, _ in client.calls]
        self.assertEqual(kinds, ["agent.create", "environment", "session", "agent.update", "session"])
        self.assertEqual(client.calls[3][1]["version"], 1)
        self.assertEqual(client.calls[4][1]["agent"]["version"], 2)
        self.assertIn("User: hi\nAssistant: echo: hi\n\nnext", out)


if __name__ == "__main__":
    unittest.main()
