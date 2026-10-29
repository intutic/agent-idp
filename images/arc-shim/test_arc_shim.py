"""Unit tests for arc_shim's JSON-RPC server: blocking sends, tasks (ARC-14..17), cancel, the turn
timeout, persistence. Standard library only, like the shim: `python3 -m unittest` in this directory
(make test-images runs it)."""

import http.server
import json
import os
import pathlib
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest import mock
import urllib.error
import urllib.parse
import urllib.request
from http.server import ThreadingHTTPServer

import arc_shim


class EchoAdapter(arc_shim.Adapter):
    name = "test-echo"

    def reply(self, prompt, history, session_id, context_id):
        return f"echo: {prompt} ({len(history) // 2} prior)"


class StepsAdapter(arc_shim.Adapter):
    """Streams a tool step, then the answer in two chunks."""
    name = "test-steps"

    def reply_stream(self, prompt, history, session_id, context_id):
        yield arc_shim.TaskEvent("tool-use", "calling lookup", {"tool": "lookup", "input": {"q": prompt}})
        yield arc_shim.TaskEvent("text", "first ")
        yield arc_shim.TaskEvent("text", "second")


class SleepAdapter(arc_shim.Adapter):
    """Runs a long CLI, so cancel and the turn timeout have a process to stop."""
    name = "test-sleep"
    pids: list = []

    def reply(self, prompt, history, session_id, context_id):
        proc = arc_shim.run_cli(["sh", "-c", "echo started; echo $$; exec sleep 30"],
                                on_line=lambda line: SleepAdapter.pids.append(line) if line.isdigit() else None)
        return proc.stdout


class FailingAdapter(arc_shim.Adapter):
    name = "test-fail"

    def reply(self, prompt, history, session_id, context_id):
        raise RuntimeError("model unreachable")


def start(adapter_cls, store=None, env=None):
    old = {k: os.environ.get(k) for k in (env or {})}
    os.environ.update(env or {})
    try:
        rt = arc_shim.Runtime.from_env("")
        handler = arc_shim.make_handler(adapter_cls(rt), arc_shim._Histories(), lambda _m: None, store)
    finally:
        for k, v in old.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v
    server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server, f"http://127.0.0.1:{server.server_address[1]}/"


def rpc(url, method, params, req_id="1"):
    body = json.dumps({"jsonrpc": "2.0", "id": req_id, "method": method, "params": params}).encode()
    req = urllib.request.Request(url, data=body, headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=40) as resp:
        if resp.headers.get("Content-Type", "").startswith("text/event-stream"):
            frames = []
            for line in resp:
                line = line.decode().strip()
                if line.startswith("data:"):
                    frames.append(json.loads(line[5:]))
            return frames
        return json.loads(resp.read())


def message(text, context_id="ctx-1", v1=False, **extra):
    part = {"text": text} if v1 else {"kind": "text", "text": text}
    msg = {"role": "ROLE_USER" if v1 else "user", "messageId": "m-1", "parts": [part], "contextId": context_id}
    msg.update(extra)
    return {"message": msg}


def wait_state(url, task_id, states, method="tasks/get", timeout=20):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        doc = rpc(url, method, {"id": task_id})["result"]
        if doc["status"]["state"] in states:
            return doc
        time.sleep(0.1)
    raise AssertionError(f"task {task_id} never reached {states}: {doc}")


class BlockingSendTest(unittest.TestCase):
    def test_v03_and_v1_answer_one_message_and_keep_history(self):
        server, url = start(EchoAdapter)
        self.addCleanup(server.shutdown)
        first = rpc(url, "message/send", message("hi"))["result"]
        self.assertEqual(first["kind"], "message")
        self.assertEqual(first["contextId"], "ctx-1")
        self.assertEqual(first["parts"][0]["text"], "echo: hi (0 prior)")
        second = rpc(url, "SendMessage", message("again", v1=True))["result"]["message"]
        self.assertEqual(second["role"], "ROLE_AGENT")
        self.assertEqual(second["parts"][0]["text"], "echo: again (1 prior)")

    def test_a_failing_turn_is_a_jsonrpc_error(self):
        server, url = start(FailingAdapter)
        self.addCleanup(server.shutdown)
        reply = rpc(url, "message/send", message("hi"))
        self.assertEqual(reply["error"]["code"], -32000)
        self.assertIn("model unreachable", reply["error"]["message"])


class TaskTest(unittest.TestCase):
    def test_non_blocking_send_returns_the_task_and_get_finds_it_finished(self):  # ARC-14
        server, url = start(StepsAdapter)
        self.addCleanup(server.shutdown)
        params = message("q")
        params["configuration"] = {"blocking": False}
        task = rpc(url, "message/send", params)["result"]
        self.assertEqual(task["kind"], "task")
        self.assertIn(task["status"]["state"], ("submitted", "working", "completed"))
        done = wait_state(url, task["id"], ("completed",))
        self.assertEqual(done["artifacts"][0]["parts"][0]["text"], "first second")
        self.assertEqual(done["status"]["message"]["parts"][0]["text"], "first second")
        steps = [m for m in done["history"] if m["role"] == "agent"]
        self.assertEqual(steps[0]["metadata"], {"agentidp.event": "tool-use", "agentidp.seq": 1})
        self.assertEqual(steps[0]["parts"][-1]["data"]["agentidp.event"]["data"]["tool"], "lookup")
        v1 = rpc(url, "GetTask", {"id": task["id"]})["result"]
        self.assertEqual(v1["status"]["state"], "TASK_STATE_COMPLETED")

    def test_v1_return_immediately(self):
        server, url = start(EchoAdapter)
        self.addCleanup(server.shutdown)
        params = message("q", v1=True)
        params["configuration"] = {"returnImmediately": True}
        task = rpc(url, "SendMessage", params)["result"]["task"]
        done = wait_state(url, task["id"], ("TASK_STATE_COMPLETED",), method="GetTask")
        self.assertEqual(done["artifacts"][0]["parts"][0]["text"], "echo: q (0 prior)")

    def test_stream_follows_every_step_then_ends_final(self):  # ARC-9 / ARC-12b
        server, url = start(StepsAdapter)
        self.addCleanup(server.shutdown)
        frames = [f["result"] for f in rpc(url, "message/stream", message("q"))]
        self.assertEqual(frames[0]["kind"], "task")
        kinds = [f["kind"] for f in frames[1:]]
        self.assertEqual(kinds[-1], "status-update")
        self.assertTrue(frames[-1]["final"])
        self.assertEqual(frames[-1]["status"]["state"], "completed")
        chunks = [f for f in frames if f["kind"] == "artifact-update"]
        self.assertEqual([c["artifact"]["parts"][0]["text"] for c in chunks], ["first ", "second"])
        self.assertEqual([c["append"] for c in chunks], [False, True])
        tool = next(f for f in frames if f["kind"] == "status-update" and not f["final"])
        self.assertEqual(tool["metadata"]["agentidp.event"], "tool-use")
        v1 = [f["result"] for f in rpc(url, "SendStreamingMessage", message("q", v1=True))]
        self.assertIn("task", v1[0])
        self.assertEqual(v1[-1]["statusUpdate"]["status"]["state"], "TASK_STATE_COMPLETED")
        self.assertTrue(any("artifactUpdate" in f for f in v1))

    def test_resubscribe_replays_a_finished_task(self):  # ARC-17
        server, url = start(StepsAdapter)
        self.addCleanup(server.shutdown)
        first = rpc(url, "message/stream", message("q"))
        task_id = first[0]["result"]["id"]
        again = [f["result"] for f in rpc(url, "tasks/resubscribe", {"id": task_id})]
        self.assertEqual(again[0]["id"], task_id)
        self.assertEqual(again[0]["metadata"]["agentidp.seq"], 3)
        self.assertEqual(again[0]["artifacts"][0]["parts"][0]["text"], "first second")
        self.assertTrue(again[-1]["final"])

    def test_cancel_stops_the_cli(self):  # ARC-15
        SleepAdapter.pids = []
        server, url = start(SleepAdapter)
        self.addCleanup(server.shutdown)
        params = message("q")
        params["configuration"] = {"blocking": False}
        task = rpc(url, "message/send", params)["result"]
        deadline = time.monotonic() + 10
        while not SleepAdapter.pids and time.monotonic() < deadline:
            time.sleep(0.05)
        self.assertTrue(SleepAdapter.pids, "the CLI never started")
        canceled = rpc(url, "tasks/cancel", {"id": task["id"]})["result"]
        done = wait_state(url, task["id"], ("canceled",)) if canceled["status"]["state"] != "canceled" else canceled
        self.assertEqual(done["status"]["state"], "canceled")
        pid = int(SleepAdapter.pids[0])
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                break
            time.sleep(0.1)
        else:
            self.fail(f"the CLI (pid {pid}) is still running after cancel")
        again = rpc(url, "tasks/cancel", {"id": task["id"]})
        self.assertEqual(again["error"]["code"], -32002)

    def test_turn_timeout_fails_the_task(self):
        server, url = start(SleepAdapter, env={arc_shim.TURN_TIMEOUT_ENV: "1"})
        self.addCleanup(server.shutdown)
        params = message("q")
        params["configuration"] = {"blocking": False}
        task = rpc(url, "message/send", params)["result"]
        done = wait_state(url, task["id"], ("failed",))
        self.assertIn("timeout", done["status"]["message"]["parts"][0]["text"])

    def test_errors(self):
        server, url = start(EchoAdapter)
        self.addCleanup(server.shutdown)
        self.assertEqual(rpc(url, "tasks/get", {"id": "nope"})["error"]["code"], -32001)
        self.assertEqual(rpc(url, "GetTask", {"id": "nope"})["error"]["code"], -32001)
        self.assertEqual(rpc(url, "tasks/pushNotificationConfig/set", {"taskId": "x"})["error"]["code"], -32003)
        self.assertEqual(rpc(url, "nope/nope", {})["error"]["code"], -32601)
        done = rpc(url, "message/send", dict(message("q"), configuration={"blocking": False}))["result"]
        wait_state(url, done["id"], ("completed",))
        follow_up = rpc(url, "message/send", message("more", taskId=done["id"]))
        self.assertEqual(follow_up["error"]["code"], -32602)


class FakeGuardian:
    """A guardian holding one model call for approval: /v1/chat/completions blocks until
    release, and /agentidp/v1/holds lists the hold meanwhile."""

    def __init__(self):
        from http.server import BaseHTTPRequestHandler
        self.release = threading.Event()
        self.calls = 0
        guardian = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def do_GET(self):
                held = [] if guardian.release.is_set() else [{"namespace": "ns", "name": "req-1", "rule": "dlp", "reason": "a secret"}]
                body = json.dumps({"holds": held}).encode()
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_POST(self):
                self.rfile.read(int(self.headers.get("Content-Length", 0)))
                guardian.calls += 1
                if not guardian.release.wait(timeout=1.5):
                    return  # the client's timeout fires first; it asks again
                body = json.dumps({"choices": [{"message": {"content": "approved answer"}}]}).encode()
                try:
                    self.send_response(200)
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                except OSError:
                    pass

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.url = f"http://127.0.0.1:{self.server.server_address[1]}/v1"


class ChatAdapter(arc_shim.Adapter):
    name = "test-chat"

    def reply(self, prompt, history, session_id, context_id):
        return arc_shim.openai_chat(self.rt, [{"role": "user", "content": prompt}], session_id, timeout=0.5)


class ApprovalHoldTest(unittest.TestCase):
    def test_a_held_call_waits_past_its_timeout_and_the_task_reports_the_hold(self):
        guardian = FakeGuardian()
        self.addCleanup(guardian.server.shutdown)
        server, url = start(ChatAdapter, env={"AGENTIDP_MODEL_BASE_URL": guardian.url})
        self.addCleanup(server.shutdown)
        body = json.dumps({"jsonrpc": "2.0", "id": "1", "method": "message/send",
                           "params": dict(message("q"), configuration={"blocking": False})}).encode()
        req = urllib.request.Request(url, data=body, headers={"Content-Type": "application/json", "X-AgentIDP-Session": "s-1"})
        with urllib.request.urlopen(req, timeout=10) as resp:
            task = json.loads(resp.read())["result"]
        deadline = time.monotonic() + 10
        doc = {}
        while time.monotonic() < deadline:
            doc = rpc(url, "tasks/get", {"id": task["id"]})["result"]
            if doc.get("metadata", {}).get("agentidp.approvals"):
                break
            time.sleep(0.1)
        self.assertEqual(doc["metadata"]["agentidp.approvals"][0]["name"], "req-1")
        doc = wait_state(url, task["id"], ("input-required",))
        status = doc["status"]["message"]
        self.assertIn("waiting for approval ns/req-1", status["parts"][0]["text"])
        self.assertEqual(status["metadata"]["agentidp.approval"]["name"], "req-1", "the status names the ApprovalRequest to decide")

        # A resubscribe follows the task through its wait: the wait, then the rest of the turn.
        frames = []
        def follow():
            req = urllib.request.Request(url, data=json.dumps({"jsonrpc": "2.0", "id": "r", "method": "tasks/resubscribe",
                                                               "params": {"id": task["id"]}}).encode(),
                                         headers={"Content-Type": "application/json", "Accept": "text/event-stream"})
            with urllib.request.urlopen(req, timeout=15) as resp:
                for raw in resp:
                    line = raw.decode().strip()
                    if line.startswith("data:"):
                        frames.append(json.loads(line[5:])["result"])
        follower = threading.Thread(target=follow, daemon=True)
        follower.start()
        time.sleep(1.5)  # past the call's own 0.5s timeout, more than once
        guardian.release.set()
        done = wait_state(url, task["id"], ("completed",))
        self.assertEqual(done["status"]["message"]["parts"][0]["text"], "approved answer")
        self.assertGreater(guardian.calls, 1, "the call was made again after it timed out while held")
        steps = [m for m in done["history"] if m["role"] == "agent" and m["metadata"]["agentidp.event"] == "status"]
        self.assertTrue(steps, "the task reported the hold as a step")
        self.assertIn("waiting for approval ns/req-1", steps[0]["parts"][0]["text"])
        self.assertNotIn("agentidp.approvals", done.get("metadata", {}))
        follower.join(timeout=10)
        states = [f.get("status", {}).get("state") for f in frames]
        self.assertIn("input-required", states)
        self.assertEqual(states[-1], "completed", f"the resubscribe ended with the task, not its wait: {states}")
        self.assertNotIn(True, [f.get("final") for f in frames[:-1]], "only the last frame is final")


class SlowModel:
    """A model that answers after delay seconds, or never (delay None); it records whether the
    client closed the connection while it waited."""

    def __init__(self, delay):
        from http.server import BaseHTTPRequestHandler
        self.closed = threading.Event()
        model = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def do_POST(self):
                self.rfile.read(int(self.headers.get("Content-Length", 0)))
                if delay is None:
                    self.connection.settimeout(10)
                    try:
                        if not self.connection.recv(1):
                            model.closed.set()
                    except OSError:
                        model.closed.set()
                    return
                time.sleep(delay)
                body = json.dumps({"choices": [{"message": {"content": "slow answer"}}]}).encode()
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.url = f"http://127.0.0.1:{self.server.server_address[1]}/v1"


class UncappedChatAdapter(arc_shim.Adapter):
    name = "test-uncapped"

    def reply(self, prompt, history, session_id, context_id):
        return arc_shim.openai_chat(self.rt, [{"role": "user", "content": prompt}], session_id)


class ModelCallTest(unittest.TestCase):
    def test_a_model_call_has_no_deadline_of_its_own(self):  # ARC-16
        import inspect
        for fn in (arc_shim.openai_chat, arc_shim.openai_chat_with_tools):
            self.assertIsNone(inspect.signature(fn).parameters["timeout"].default, fn.__name__)
        model = SlowModel(1.0)
        self.addCleanup(model.server.shutdown)
        server, url = start(UncappedChatAdapter, env={"AGENTIDP_MODEL_BASE_URL": model.url})
        self.addCleanup(server.shutdown)
        task = rpc(url, "message/send", dict(message("q"), configuration={"blocking": False}))["result"]
        done = wait_state(url, task["id"], ("completed", "failed"))
        self.assertEqual(done["status"]["message"]["parts"][0]["text"], "slow answer")

    def test_cancelling_a_task_ends_its_waiting_model_call(self):  # ARC-15
        model = SlowModel(None)
        self.addCleanup(model.server.shutdown)
        server, url = start(UncappedChatAdapter, env={"AGENTIDP_MODEL_BASE_URL": model.url})
        self.addCleanup(server.shutdown)
        task = rpc(url, "message/send", dict(message("q"), configuration={"blocking": False}))["result"]
        wait_state(url, task["id"], ("working",))
        time.sleep(0.3)  # the call is in flight
        rpc(url, "tasks/cancel", {"id": task["id"]})
        self.assertEqual(wait_state(url, task["id"], ("canceled",))["status"]["state"], "canceled")
        self.assertTrue(model.closed.wait(5), "the model call's connection was closed, not left waiting")


class StoreTest(unittest.TestCase):
    def test_an_unwritable_workspace_keeps_tasks_in_memory(self):
        with tempfile.TemporaryDirectory() as d:
            locked = pathlib.Path(d) / "ro"
            locked.mkdir()
            locked.chmod(0o500)
            try:
                store = arc_shim._TaskStore(locked / ".arc" / "tasks")
                task = arc_shim.Task("t", "c", "", "q", "m")
                store.add(task)
                task.finish("completed")
                self.assertIs(store.get("t"), task)
            finally:
                locked.chmod(0o700)

    def test_finished_tasks_survive_a_restart_and_running_ones_fail(self):
        with tempfile.TemporaryDirectory() as d:
            directory = pathlib.Path(d) / ".arc" / "tasks"
            store = arc_shim._TaskStore(directory)
            done = arc_shim.Task("t-done", "c", "", "q", "m")
            store.add(done)
            done.emit(arc_shim.TaskEvent("text", "answer"))
            done.finish("completed")
            running = arc_shim.Task("t-running", "c", "", "q", "m")
            store.add(running)
            running.start()

            restored = arc_shim._TaskStore(directory)
            self.assertEqual(restored.get("t-done").snapshot()["output"], "answer")
            self.assertEqual(restored.get("t-done").state, "completed")
            self.assertEqual(restored.get("t-running").state, "failed")
            self.assertIn("restarted", restored.get("t-running").error)


if __name__ == "__main__":
    unittest.main()


class AskAdapter(arc_shim.Adapter):
    """Asks its caller once mid-turn (as TrueForge's tool approvals do) and answers with what the
    caller sent."""
    name = "test-ask"

    def reply(self, prompt, history, session_id, context_id):
        parts = arc_shim.current_task().ask({"text": "approve the deploy?", "kind": "tool-approval", "tool": "deploy"}, timeout=10)
        data = [p.get("data") for p in parts or [] if p.get("kind") == "data"]
        return f"caller said {data}"


class AskTest(unittest.TestCase):
    def test_a_turn_that_asks_waits_for_its_callers_message_on_the_task(self):
        server, url = start(AskAdapter)
        self.addCleanup(server.shutdown)
        task = rpc(url, "message/send", dict(message("deploy"), configuration={"blocking": False}))["result"]
        doc = wait_state(url, task["id"], ("input-required",))
        self.assertEqual(doc["status"]["message"]["metadata"]["agentidp.input"]["tool"], "deploy")
        # A blocking send stops at the question too, answering the task.
        blocked = rpc(url, "message/send", message("deploy again"))["result"]
        self.assertEqual(blocked["kind"], "task")
        self.assertEqual(blocked["status"]["state"], "input-required")
        # The caller answers on the task; the turn goes on with it.
        answer = {"kind": "message", "role": "user", "messageId": "a1", "taskId": task["id"],
                  "parts": [{"kind": "data", "data": {"agentidp.input": {"verdict": "approve"}}}]}
        self.assertNotIn("error", rpc(url, "message/send", {"message": answer}))
        done = wait_state(url, task["id"], ("completed",))
        self.assertIn("'verdict': 'approve'", done["status"]["message"]["parts"][0]["text"])
        # A task that asks for nothing takes no message.
        again = rpc(url, "message/send", {"message": dict(answer, messageId="a2")})
        self.assertEqual(again["error"]["code"], -32602)


class TaskBriefAdapter(arc_shim.Adapter):
    """Reports what the turn sees: an env var in a CLI it runs, and the tools it has."""
    name = "test-brief"

    def reply(self, prompt, history, session_id, context_id):
        out = arc_shim.run_cli(["sh", "-c", "printf %s \"$OBS_VAR\""]).stdout
        names = sorted(t.name for t in arc_shim.bound_tools(self.rt))
        return f"env={out} tools={','.join(names)}"


class TurnToolsTest(unittest.TestCase):
    def test_a_call_on_another_thread_is_the_turns_step(self):
        rt = arc_shim.Runtime.from_env("")
        fake = [arc_shim.BoundTool("echo", "echoes", {"type": "object"}, lambda args: "said " + args["text"]),
                arc_shim.BoundTool("boom", "fails", {"type": "object"}, lambda args: 1 / 0)]
        old = arc_shim._tools_cache
        arc_shim._tools_cache = fake
        self.addCleanup(setattr, arc_shim, "_tools_cache", old)
        self.assertIs(arc_shim.turn_tools(rt), fake, "a blocking send has no task to record steps on")
        task = arc_shim.Task("t-turn-tools", "ctx", "s1", "q", "m")
        arc_shim._current.task = task
        try:
            tools = {t.name: t for t in arc_shim.turn_tools(rt)}
        finally:
            arc_shim._current.task = None
        errors = []

        def frameworks_own_thread():
            self.assertEqual(tools["echo"].call({"text": "hi"}), "said hi")
            try:
                tools["boom"].call({})
            except ZeroDivisionError as e:
                errors.append(e)

        worker = threading.Thread(target=frameworks_own_thread)
        worker.start()
        worker.join(5)
        self.assertEqual(len(errors), 1, "the tool's own error, as it was")
        steps = [(e["kind"], e["text"], e["data"].get("isError", False)) for e in task.snapshot()["events"]]
        self.assertEqual(steps[0], ("tool-use", "echo", False))
        self.assertEqual(steps[1], ("tool-result", "said hi", False))
        self.assertEqual(steps[2], ("tool-use", "boom", False))
        self.assertEqual(steps[3][0::2], ("tool-result", True))


class IntuticGateTest(unittest.TestCase):
    """With AGENTIDP_INTUTIC_GATE_URL set, Intutic's gate is asked before each platform tool runs; a call it
    refuses or holds answers as the tool's own error, and a gate that cannot answer refuses."""

    def serve_gate(self, answer):
        asked = []

        class Gate(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_POST(self):  # noqa: N802
                asked.append(json.loads(self.rfile.read(int(self.headers["Content-Length"]))))
                raw = json.dumps(answer(asked[-1])).encode()
                self.send_response(200)
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

        srv = ThreadingHTTPServer(("127.0.0.1", 0), Gate)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.shutdown)
        return f"http://127.0.0.1:{srv.server_address[1]}/check", asked

    def gated(self, url):
        os.environ[arc_shim.INTUTIC_GATE_URL_ENV] = url
        self.addCleanup(os.environ.pop, arc_shim.INTUTIC_GATE_URL_ENV, None)
        ran = []
        return arc_shim._gated(arc_shim.BoundTool("reverse", "", {}, lambda a: ran.append(a) or "cba")), ran

    def test_a_refused_call_does_not_run(self):
        url, asked = self.serve_gate(lambda q: {"allowed": q["tool"] != "reverse",
                                                "message": "[Intutic Governance] HELD: reverse needs approval"})
        tool, ran = self.gated(url)
        task = arc_shim.Task("t-gate", "ctx", "s-gate", "q", "m")
        arc_shim._current.task = task
        self.addCleanup(setattr, arc_shim._current, "task", None)
        self.assertEqual(tool.call({"text": "abc"}), "error: [Intutic Governance] HELD: reverse needs approval",
                         "a refusal answers as a tool's own error does")
        self.assertEqual(ran, [], "the refused tool ran")
        self.assertEqual(asked, [{"tool": "reverse", "input": {"text": "abc"}, "session": "s-gate"}])

    def test_an_allowed_call_runs(self):
        url, _ = self.serve_gate(lambda q: {"allowed": True})
        tool, ran = self.gated(url)
        self.assertEqual(tool.call({"text": "abc"}), "cba")
        self.assertEqual(ran, [{"text": "abc"}])

    def test_a_gate_that_cannot_answer_refuses(self):
        tool, ran = self.gated("http://127.0.0.1:9/check")
        self.assertRegex(tool.call({}), "^error: .*could not be reached")
        self.assertEqual(ran, [])


class IntuticHooksTest(unittest.TestCase):
    """The gates' hook config, written by `intutic gates install` in the shared volume, is merged
    into the CLI's own: what the CLI's config already holds is kept, and the hooks are added."""

    def setUp(self):
        self.src = pathlib.Path(tempfile.mkdtemp()) / "home"
        self.home = pathlib.Path(tempfile.mkdtemp())
        (self.src / ".claude").mkdir(parents=True)
        (self.src / ".claude" / "settings.json").write_text(json.dumps(
            {"permissions": {"deny": []}, "hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [{"command": "node /g/claude.js"}]}]}}))
        (self.src / ".codex").mkdir()
        (self.src / ".codex" / "hooks.json").write_text(json.dumps({"hooks": {"PreToolUse": [{"command": "node /g/codex.js"}]}}))
        (self.src / ".intutic" / "hooks").mkdir(parents=True)
        (self.src / ".intutic" / "hooks" / "policy-snapshot.rules").write_text("rules")
        os.environ[arc_shim.INTUTIC_HOOKS_HOME_ENV] = str(self.src)
        self.addCleanup(os.environ.pop, arc_shim.INTUTIC_HOOKS_HOME_ENV, None)
        # wait_intutic_hooks links into HOME: never the developer's own.
        patcher = mock.patch.dict(os.environ, {"HOME": str(self.home)})
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_hooks_are_merged_into_the_clis_own_config(self):
        (self.home / ".claude").mkdir()
        (self.home / ".claude" / "settings.json").write_text(json.dumps(
            {"model": "mine", "hooks": {"PreToolUse": [{"matcher": "Write", "hooks": [{"command": "own"}]}]}}))
        arc_shim.link_intutic_hooks(self.home)
        got = json.loads((self.home / ".claude" / "settings.json").read_text())
        self.assertEqual(got["model"], "mine", "the CLI's own setting is kept")
        self.assertEqual([h["matcher"] for h in got["hooks"]["PreToolUse"]], ["Write", "Bash"], "the gate's hook is added to the CLI's")
        self.assertFalse((self.home / ".intutic").exists(), "the gates' own files stay where the hooks find them")
        arc_shim.link_intutic_hooks(self.home)
        again = json.loads((self.home / ".claude" / "settings.json").read_text())
        self.assertEqual(len(again["hooks"]["PreToolUse"]), 2, "linking twice adds nothing")

    def test_a_remapped_directory_and_one_file(self):
        codex_home = self.home / "codex-home"
        written = arc_shim.link_intutic_hooks(self.home, remap={".codex": codex_home}, only=".codex/hooks.json")
        self.assertEqual(written, [str(codex_home / "hooks.json")])
        self.assertFalse((self.home / ".claude").exists(), "only the named file")

    def test_a_remapped_prefix_of_two_directories(self):
        (self.src / ".pi" / "agent" / "extensions").mkdir(parents=True)
        (self.src / ".pi" / "agent" / "extensions" / "gate.js").write_text("// gate")
        agent_dir = self.home / "pi-agent"
        written = arc_shim.link_intutic_hooks(self.home, remap={".pi/agent": agent_dir}, only=".pi/agent/extensions/gate.js")
        self.assertEqual(written, [str(agent_dir / "extensions" / "gate.js")])

    def test_the_shim_does_not_start_without_the_hooks(self):
        with self.assertRaisesRegex(RuntimeError, "not started ungated"):
            arc_shim.wait_intutic_hooks(timeout=0.2)
        (self.src.parent / "ready").write_text("now")
        arc_shim.wait_intutic_hooks(timeout=1)
        self.assertTrue((self.home / ".claude" / "settings.json").exists(), "linked into HOME")

    def test_a_family_with_a_home_per_conversation_links_there(self):
        (self.src.parent / "ready").write_text("now")
        with mock.patch.object(arc_shim, "HOOKS_LINKED_BY_FAMILY", True):
            arc_shim.wait_intutic_hooks(timeout=1)
        self.assertFalse((self.home / ".claude").exists(), "the shim's HOME is not the CLI's")

    def test_yaml_entries_are_added(self):
        (self.src / ".hermes").mkdir()
        (self.src / ".hermes" / "config.yaml").write_text("hooks:\n  pre_tool_call:\n    - command: /g/hermes.sh\n")
        (self.home / ".hermes").mkdir()
        own = "# the CLI's own\nmodel:\n  default: m1\ntools:\n  tool_search: false\n"
        (self.home / ".hermes" / "config.yaml").write_text(own)
        arc_shim.link_intutic_hooks(self.home)
        arc_shim.link_intutic_hooks(self.home)
        got = (self.home / ".hermes" / "config.yaml").read_text()
        self.assertEqual(got, own + "hooks:\n  pre_tool_call:\n    - command: /g/hermes.sh\n", "added once, the CLI's own kept as written")
        (self.home / ".hermes" / "config.yaml").write_text("hooks:\n  other: x\n")
        with self.assertRaisesRegex(RuntimeError, "sets hooks: already"):
            arc_shim.link_intutic_hooks(self.home)

    def test_nothing_without_the_gates(self):
        os.environ.pop(arc_shim.INTUTIC_HOOKS_HOME_ENV)
        self.assertEqual(arc_shim.link_intutic_hooks(self.home), [])
        arc_shim.wait_intutic_hooks(timeout=0)


class TaskBriefTest(unittest.TestCase):
    def test_a_sends_task_part_reaches_the_workspace_the_turns_processes_and_its_tools(self):
        from http.server import BaseHTTPRequestHandler
        seen = {}

        class MCP(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def do_POST(self):
                req = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))))
                seen["header"] = self.headers.get("X-Obs")
                result = {"tools": [{"name": "search", "description": "s", "inputSchema": {"type": "object"}}]}
                body = json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": result}).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        mcp = ThreadingHTTPServer(("127.0.0.1", 0), MCP)
        threading.Thread(target=mcp.serve_forever, daemon=True).start()
        self.addCleanup(mcp.shutdown)
        ws = tempfile.mkdtemp()
        old = os.environ.get("AGENTIDP_WORKSPACE")
        os.environ["AGENTIDP_WORKSPACE"] = ws
        self.addCleanup(lambda: os.environ.pop("AGENTIDP_WORKSPACE") if old is None else os.environ.__setitem__("AGENTIDP_WORKSPACE", old))
        server, url = start(TaskBriefAdapter)
        self.addCleanup(server.shutdown)
        brief = {"files": [{"path": ".skills/demo/SKILL.md", "content": "# demo"}, {"path": "../outside", "content": "no"}],
                 "env": {"OBS_VAR": "hello"},
                 "tools": [{"name": "Docs", "url": f"http://127.0.0.1:{mcp.server_address[1]}/mcp", "headers": {"X-Obs": "1"}}]}
        msg = message("go")
        msg["message"]["parts"].append({"kind": "data", "data": {"agentidp.task": brief}})
        task = rpc(url, "message/send", dict(msg, configuration={"blocking": False}))["result"]
        done = wait_state(url, task["id"], ("completed",))
        self.assertEqual(done["status"]["message"]["parts"][0]["text"], "env=hello tools=search")
        self.assertEqual(seen["header"], "1", "the task's MCP server's headers go with every call")
        self.assertEqual(open(os.path.join(ws, ".skills/demo/SKILL.md")).read(), "# demo")
        self.assertFalse(os.path.exists(os.path.join(os.path.dirname(ws), "outside")), "a path that leaves the workspace is not written")


class ConversationsTest(unittest.TestCase):
    class Proc:
        def __init__(self):
            self.alive, self.closed, self.last_used = True, False, time.monotonic()
            self.turn_lock = threading.Lock()

        def close(self):
            self.alive, self.closed = False, True

    def test_kept_remade_and_restarted_for_new_tools(self):
        made = []
        convs = arc_shim.Conversations(lambda c, s: made.append(self.Proc()) or made[-1], 1800, "test")
        first = convs.get("ctx", "s1")
        self.assertIs(convs.get("ctx", "s1"), first, "a conversation keeps its process")
        self.assertIsNot(convs.get("ctx", "s2"), first, "another session is another conversation")
        first.alive = False
        second = convs.get("ctx", "s1")
        self.assertIsNot(second, first, "an exited process is made again")
        rt = arc_shim.Runtime.from_env("")
        with second.turn_lock:
            arc_shim.add_task_tools(rt, [{"name": f"late-{time.monotonic_ns()}", "url": "http://127.0.0.1:9/mcp"}])
            self.assertIs(convs.get("ctx", "s1"), second, "a process with a turn running is not restarted under it")
        third = convs.get("ctx", "s1")
        self.assertTrue(second.closed, "a process started before a task added tools is stopped...")
        self.assertIsNot(third, second, "...and made again, so the agent lists the new tools")
        self.assertIs(convs.get("ctx", "s1"), third)

    def test_an_exited_conversation_is_closed_before_it_is_made_again(self):
        made = []
        convs = arc_shim.Conversations(lambda c, s: made.append(self.Proc()) or made[-1], 1800, "test")
        first = convs.get("ctx", "s1")
        first.alive = False  # the agent exited; a server it ran beside it may not have
        self.assertIsNot(convs.get("ctx", "s1"), first)
        self.assertTrue(first.closed, "what is left of it is stopped")

    def test_past_max_live_the_least_recently_used_idle_conversation_is_closed(self):
        made = []
        convs = arc_shim.Conversations(lambda c, s: made.append(self.Proc()) or made[-1], 1800, "test", max_live=2)
        a, b = convs.get("a", "s"), convs.get("b", "s")
        a.last_used, b.last_used = 2.0, 1.0
        with a.turn_lock:
            c = convs.get("c", "s")
        self.assertTrue(b.closed, "the least recently used idle one goes")
        self.assertFalse(a.closed or c.closed)
        with a.turn_lock, c.turn_lock:
            convs.get("d", "s")
        self.assertFalse(a.closed or c.closed, "one with a turn running is never closed under it")
        self.assertIsNot(convs.get("b", "s"), b, "a closed one is made again when its conversation comes back")


class SessionModelProxyTest(unittest.TestCase):
    def test_one_proxy_with_the_session_in_the_path(self):
        seen = []

        class Upstream(http.server.BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def do_POST(self):
                seen.append((self.path, self.headers.get("X-AgentIDP-Session")))
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b"ok")

        up = ThreadingHTTPServer(("127.0.0.1", 0), Upstream)
        threading.Thread(target=up.serve_forever, daemon=True).start()
        self.addCleanup(up.shutdown)
        rt = arc_shim.Runtime.from_env("")
        rt.model_base_url = f"http://127.0.0.1:{up.server_address[1]}/v1"
        a, b = arc_shim.session_model_url(rt, "sess-a"), arc_shim.session_model_url(rt, "sess-b")
        self.assertEqual(arc_shim.session_model_url(rt, "sess-a"), a, "a session's URL is the same every time")
        self.assertEqual(urllib.parse.urlsplit(a).port, urllib.parse.urlsplit(b).port, "one proxy serves every session")
        self.assertTrue(a.endswith("/s/" + arc_shim.state_key("sess-a") + "/v1"), a)
        for url in (a, b):
            urllib.request.urlopen(urllib.request.Request(url + "/chat/completions?x=1", b"{}", method="POST"), timeout=5).read()
        self.assertEqual(seen, [("/v1/chat/completions?x=1", "sess-a"), ("/v1/chat/completions?x=1", "sess-b")])
        # A named URL moves with each registration (one model URL, each turn's session).
        named = arc_shim.session_model_url(rt, "sess-c", key="fixed")
        self.assertTrue(named.endswith("/s/fixed/v1"), named)
        self.assertEqual(arc_shim.session_model_url(rt, "sess-d", key="fixed"), named)
        urllib.request.urlopen(urllib.request.Request(named + "/chat/completions", b"{}", method="POST"), timeout=5).read()
        self.assertEqual(seen[-1], ("/v1/chat/completions", "sess-d"))
        port = urllib.parse.urlsplit(a).port
        with self.assertRaises(urllib.error.HTTPError) as unknown:
            urllib.request.urlopen(urllib.request.Request(f"http://127.0.0.1:{port}/s/nobody/v1/chat/completions", b"{}", method="POST"), timeout=5)
        self.assertEqual(unknown.exception.code, 404)


@unittest.skipUnless(sys.platform.startswith("linux"), "PR_SET_PDEATHSIG is Linux's")
class LastingProcessTest(unittest.TestCase):
    CHILD = ("import ctypes, signal, sys, time; ctypes.CDLL(None).prctl(1, signal.SIGTERM); "  # PR_SET_PDEATHSIG
             "print('ready', flush=True); time.sleep(30)")

    def start_from_a_turn(self, popen):
        """Starts the child from a thread that then ends, as a task's worker thread does."""
        box = {}

        def turn():
            box["p"] = popen([sys.executable, "-c", self.CHILD], stdout=subprocess.PIPE, text=True)
            box["p"].stdout.readline()  # the child has asked for its signal while the thread lives

        t = threading.Thread(target=turn)
        t.start()
        t.join()
        time.sleep(1)
        self.addCleanup(box["p"].kill)
        return box["p"]

    def test_a_lasting_process_outlives_the_turn_that_starts_it(self):
        self.assertIsNotNone(self.start_from_a_turn(subprocess.Popen).poll(),
                             "the hazard: forked from the turn's thread, the child dies with it")
        self.assertIsNone(self.start_from_a_turn(arc_shim.popen_lasting).poll(),
                          "forked from the shim's lasting thread, it lives on")


class ModelProxyEnvTest(unittest.TestCase):
    """A model URL outside the cluster (a vendor's API) goes through HTTPS_PROXY, the egress
    gateway, as every other client in the sandbox does; NO_PROXY's hosts go direct."""

    def setUp(self):
        self.saved = {k: os.environ.get(k) for k in ("HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy")}
        for k in self.saved:
            os.environ.pop(k, None)
        self.seen = []
        seen = self.seen

        class Proxy(arc_shim.BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_CONNECT(self):
                seen.append(("CONNECT", self.path))
                self.send_error(403, "no tunnels here")

            def do_POST(self):
                seen.append(("POST", self.path))
                body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        self.server = arc_shim.ThreadingHTTPServer(("127.0.0.1", 0), Proxy)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.proxy = f"http://127.0.0.1:{self.server.server_address[1]}"

    def tearDown(self):
        self.server.shutdown()
        for k, v in self.saved.items():
            if v is not None:
                os.environ[k] = v

    def test_a_vendor_url_goes_through_the_proxy(self):
        os.environ["HTTP_PROXY"] = os.environ["HTTPS_PROXY"] = self.proxy
        os.environ["NO_PROXY"] = "localhost,127.0.0.1,.svc,.cluster.local"
        status, body = arc_shim._post_model("http://api.vendor.example/v1/chat/completions", b"{}", {}, 5)
        self.assertEqual((status, body), (200, b"{}"))
        self.assertEqual(self.seen[-1], ("POST", "http://api.vendor.example/v1/chat/completions"), "absolute-form through an HTTP proxy")
        with self.assertRaises(OSError):
            arc_shim._post_model("https://api.vendor.example/v1/chat/completions", b"{}", {}, 5)
        self.assertEqual(self.seen[-1], ("CONNECT", "api.vendor.example:443"), "a tunnel through the proxy for TLS")

    def test_no_proxy_hosts_go_direct(self):
        os.environ["HTTPS_PROXY"] = os.environ["HTTP_PROXY"] = "http://127.0.0.1:9"
        os.environ["NO_PROXY"] = "127.0.0.1"
        status, _ = arc_shim._post_model(self.proxy + "/v1/x", b"{}", {}, 5)
        self.assertEqual(status, 200)
        self.assertEqual(self.seen[-1], ("POST", "/v1/x"))


class EgressCATest(unittest.TestCase):
    """A vendor-hosted model's sandbox trusts the agent's egress CA as well as the system's."""

    def setUp(self):
        self.saved = {k: os.environ.get(k) for k in arc_shim.EGRESS_CA_VARS + (arc_shim.EGRESS_CA_ENV,)}
        self.dir = tempfile.mkdtemp()

    def tearDown(self):
        for k, v in self.saved.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v

    def test_no_ca_changes_nothing(self):
        os.environ.pop(arc_shim.EGRESS_CA_ENV, None)
        for k in arc_shim.EGRESS_CA_VARS:
            os.environ.pop(k, None)
        self.assertIsNone(arc_shim.trust_egress_ca(self.dir))
        self.assertFalse(any(k in os.environ for k in arc_shim.EGRESS_CA_VARS))

    def test_the_bundle_is_the_systems_roots_and_the_agents_ca(self):
        system = os.path.join(self.dir, "system.pem")
        ca = os.path.join(self.dir, "ca.crt")
        with open(system, "w") as f:
            f.write("-----BEGIN CERTIFICATE-----\nsystem\n-----END CERTIFICATE-----\n")
        with open(ca, "w") as f:
            f.write("-----BEGIN CERTIFICATE-----\nagent\n-----END CERTIFICATE-----\n")
        os.environ[arc_shim.EGRESS_CA_ENV] = ca
        os.environ["SSL_CERT_FILE"] = system
        bundle = arc_shim.trust_egress_ca(self.dir)
        text = pathlib.Path(bundle).read_text()
        self.assertIn("system", text)
        self.assertIn("agent", text)
        for k in ("SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO"):
            self.assertEqual(os.environ[k], bundle, k)
        self.assertEqual(os.environ["NODE_EXTRA_CA_CERTS"], ca, "Node adds to its own roots: the CA alone")
        self.assertEqual(arc_shim.trust_egress_ca(self.dir), bundle, "a second call keeps the system roots it read first")
        self.assertEqual(pathlib.Path(bundle).read_text(), text)


class TranscriptTest(unittest.TestCase):
    def test_turns_outlive_the_process_and_preface_the_prompt(self):
        with tempfile.TemporaryDirectory() as d:
            path = pathlib.Path(d) / "c" / "transcript.jsonl"
            self.assertEqual(arc_shim.Transcript(path).preface("hi"), "hi", "no conversation yet: the prompt as it is")
            arc_shim.Transcript(path).append("first", "one")
            arc_shim.Transcript(path).append("second", "two")
            with path.open("a") as f:
                f.write('{"user": "cut sho')  # a stop mid-write
            arc_shim.Transcript(path).append("after", "the stop")
            again = arc_shim.Transcript(path)
            self.assertEqual([t["user"] for t in again.turns()], ["first", "second", "after"], "a torn line costs only itself")
            text = again.preface("third")
            self.assertTrue(text.startswith("The conversation so far:\nUser: first\nYou: one\nUser: second\nYou: two\nUser: after"), text)
            self.assertTrue(text.endswith("Now:\nthird"))

    def test_an_adapters_history_as_a_preface(self):
        history = [{"role": "user", "content": "my word is kiwi"}, {"role": "agent", "content": "noted"}]
        self.assertEqual(arc_shim.history_turns(history), [("my word is kiwi", "noted")])
        self.assertEqual(arc_shim.preface("what was it?", arc_shim.history_turns(history)),
                         "The conversation so far:\nUser: my word is kiwi\nYou: noted\n\nNow:\nwhat was it?")
        self.assertEqual(arc_shim.preface("hi", []), "hi")
