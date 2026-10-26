"""Tests for harness-agentico's adapter: its configs, its answers to the supervisor's requests, its
steps, and a conversation's turns against a fake `agentico` server (its supervisor API)."""

import json
import os
import pathlib
import sys
import tempfile
import textwrap
import threading
import time
import unittest

_TMP = tempfile.TemporaryDirectory()
os.environ["AGENTIDP_WORKSPACE"] = os.path.join(_TMP.name, "ws")
os.environ.setdefault("AGENTIDP_MODEL_BASE_URL", "http://127.0.0.1:9/v1")
os.environ.setdefault("AGENTIDP_MODEL_NAME", "m1")
os.environ["ARC_MODEL_PROXY_PORT"] = "0"
os.environ["ARC_LOCAL_MCP_PORT"] = "0"

import arc_shim  # noqa: E402
import main  # noqa: E402

# A fake `agentico server`: writes its discovery file, then serves the supervisor routes the
# adapter uses. A message is answered "fake: <text>" after a tool use and its result; one that
# says "permission" first waits for the permission's answer and adds its decision.
FAKE = textwrap.dedent('''\
    #!PYTHON
    import json, os, sys, threading
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
    port = int(sys.argv[sys.argv.index("--listen") + 1].split(":")[1])
    runtime = os.environ["AGENTICO_RUNTIME_DIR"]
    lock = threading.Condition()
    st = {"head_seq": 0, "log": [], "decision": None,
          "state": {"generation": 0, "head_seq": 0, "lifecycle": "stopped", "last_turn_outcome": "none",
                    "settings": {"harness": "", "model": "", "effort": ""}, "pending_requests": [], "stream_epoch": "e1"}}
    def commit(record):
        with lock:
            st["head_seq"] += 1
            record["seq"] = st["head_seq"]
            st["state"]["head_seq"] = st["head_seq"]
            st["log"].append({"kind": "record", "seq": record["seq"], "record": record})
            lock.notify_all()
        return record
    def set_state(**kw):
        with lock:
            st["state"].update(kw)
            st["log"].append({"kind": "state", "state": json.loads(json.dumps(st["state"]))})
            lock.notify_all()
    def run_turn(text):
        set_state(lifecycle="running", last_turn_outcome="none")
        if "hold" in text:
            # Held until interrupted: the server then ends the turn with no record of its own, so
            # head_seq stays at the turn's user message.
            with lock:
                lock.wait_for(lambda: st.get("interrupted"), 20)
                st["interrupted"] = False
            set_state(lifecycle="idle", last_turn_outcome="interrupted")
            return
        if "permission" in text:
            set_state(pending_requests=[{"request_id": "p1", "session_id": "s", "tool_name": "bash", "input": {"cmd": "ls"}}])
            with lock:
                lock.wait_for(lambda: st["decision"] is not None, 20)
            set_state(pending_requests=[])
            text = text + " " + str(st["decision"])
        commit({"kind": "tool_use", "messages": [{"tool_name": "echo", "input": {"text": text}}]})
        commit({"kind": "tool_result", "messages": [{"text": "echoed " + text}]})
        commit({"kind": "assistant", "messages": [{"text": "fake: " + text}]})
        set_state(lifecycle="idle", last_turn_outcome="completed")
    class H(BaseHTTPRequestHandler):
        def log_message(self, *a):
            pass
        def send_json(self, body, code=200):
            raw = json.dumps(body).encode()
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)
        def body(self):
            return json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
        def authed(self):
            if self.headers.get("Authorization") == "Bearer tok":
                return True
            self.send_json({"error": "unauthorized"}, 401)
            return False
        def do_GET(self):
            if not self.authed():
                return
            if self.path == "/api/v1/supervisor/state":
                with lock:
                    return self.send_json({"state": dict(st["state"])})
            if self.path.startswith("/api/v1/supervisor/events"):
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.end_headers()
                after = int(self.path.split("after=")[1].split("&")[0])
                with lock:
                    # Replayed from the cursor, as the server does: what followed the record seq after.
                    sent = 0
                    for i, ev in enumerate(st["log"]):
                        if ev["kind"] == "record" and ev["seq"] <= after:
                            sent = i + 1
                try:
                    while True:
                        with lock:
                            lock.wait_for(lambda: len(st["log"]) > sent, 30)
                            new, sent = st["log"][sent:], len(st["log"])
                        for ev in new:
                            self.wfile.write(("data: " + json.dumps(ev) + "\\n\\n").encode())
                            self.wfile.flush()
                except (BrokenPipeError, ConnectionResetError):
                    return  # the adapter's turn ended, and it hung up
            self.send_json({}, 404)
        def do_PATCH(self):
            if not self.authed():
                return
            b = self.body()
            with lock:
                st["state"]["settings"].update({k: b[k] for k in ("harness", "model") if k in b})
                return self.send_json({"state": dict(st["state"])})
        def do_POST(self):
            if not self.authed():
                return
            b = self.body()
            if self.path == "/api/v1/supervisor/messages":
                rec = commit({"kind": "user", "messages": [{"text": b["text"]}]})
                threading.Thread(target=run_turn, args=(b["text"],), daemon=True).start()
                return self.send_json({"record": rec})
            if self.path == "/api/v1/permissions/answer":
                with lock:
                    st["decision"] = b["decision"]
                    lock.notify_all()
                return self.send_json({})
            if self.path == "/api/v1/supervisor/interrupt":
                with lock:
                    st["interrupted"] = True
                    lock.notify_all()
                return self.send_json({"result": "accepted"})
            self.send_json({}, 404)
    srv = ThreadingHTTPServer(("127.0.0.1", port), H)
    with open(os.path.join(runtime, ".agentico-server.json"), "w") as f:
        json.dump({"base_url": "http://127.0.0.1:%d" % port, "auth_token": "tok", "epoch": "e1"}, f)
    srv.serve_forever()
    ''').replace("PYTHON", sys.executable)


class ConfigTest(unittest.TestCase):
    def test_opencode_names_only_the_platforms_model_and_tools(self):
        c = main.opencode_config("http://127.0.0.1:4010/s/k/v1", "m1", "key", "http://127.0.0.1:4011/mcp")
        self.assertEqual(list(c["provider"]), ["agentidp"])
        self.assertEqual(c["provider"]["agentidp"]["options"]["baseURL"], "http://127.0.0.1:4010/s/k/v1")
        self.assertEqual(c["model"], "agentidp/m1")
        self.assertEqual(c["mcp"]["agentidp"]["url"], "http://127.0.0.1:4011/mcp")
        self.assertNotIn("mcp", main.opencode_config("u", "m1", "k", ""))

    def test_agentico_puts_every_phase_on_the_platforms_model(self):
        c = json.loads(main.agentico_config("m1", "/w/repo"))
        self.assertEqual(set(c["defaults"]["models"].values()), {"agentidp/m1"})
        self.assertEqual(c["repos"], {"repo": {"path": "/w/repo"}})
        self.assertEqual(json.loads(main.agentico_config("m1", ""))["repos"], {})


class AnswerTest(unittest.TestCase):
    def test_a_permission_is_allowed_once_on_approve_and_denied_otherwise(self):
        req = {"request_id": "p1", "session_id": "s1", "tool_name": "bash"}
        approve = [{"kind": "data", "data": {"agentidp.input": {"verdict": "approve"}}}]
        self.assertEqual(main.answer_for(req, approve),
                         ("/api/v1/permissions/answer", {"request_id": "p1", "session_id": "s1", "decision": "allow_once"}))
        self.assertEqual(main.answer_for(req, [{"kind": "text", "text": "no"}])[1]["decision"], "deny")

    def test_a_question_gets_the_callers_text_for_each_question(self):
        req = {"request_id": "q1", "questions": [{"index": 1, "text": "Which?"}, {"index": 2, "text": "Why?"}]}
        route, body = main.answer_for(req, [{"kind": "text", "text": "the first"}])
        self.assertEqual(route, "/api/v1/prompts/ask-user/answer")
        self.assertEqual(body["answers"], {"1": "the first", "2": "the first"})


class StepTest(unittest.TestCase):
    def test_records_become_steps(self):
        records = ({"kind": "assistant", "messages": [{"text": "hi"}]}, {"kind": "tool_use", "messages": [{"tool_name": "echo"}]},
                   {"kind": "tool_result", "messages": [{"text": "out"}]}, {"kind": "user", "messages": [{"text": "x"}]})
        self.assertEqual([e.kind for r in records for e in main.step(r)], ["text", "tool-use", "tool-result"])


class ConversationTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        bindir = pathlib.Path(_TMP.name, "bin")
        bindir.mkdir(exist_ok=True)
        fake = bindir / "agentico"
        fake.write_text(FAKE)
        fake.chmod(0o755)
        os.environ["PATH"] = f"{bindir}{os.pathsep}{os.environ['PATH']}"
        cls.adapter = main.AgenticoAdapter(arc_shim.Runtime.from_env(""))

    @classmethod
    def tearDownClass(cls):
        for conv, _ in cls.adapter._conversations._items.values():
            conv.close()

    def run_turn(self, prompt, context, answer=None, cancel=False):
        task = arc_shim.Task(f"t-{time.monotonic_ns()}", context, "s1", prompt, "m")
        worker = threading.Thread(target=arc_shim._run_task, args=(self.adapter, arc_shim._Histories(), task, lambda _m: None))
        worker.start()
        if cancel:
            deadline = time.monotonic() + 20
            while task.snapshot()["state"] != "working":
                self.assertLess(time.monotonic(), deadline, "the turn never started")
                time.sleep(0.05)
            time.sleep(0.5)
            self.assertTrue(task.cancel())
        if answer is not None:
            deadline = time.monotonic() + 20
            while task.snapshot()["state"] != "input-required":
                self.assertLess(time.monotonic(), deadline, "the turn never asked")
                time.sleep(0.05)
            self.assertTrue(task.answer(answer))
        worker.join(30)
        return task.snapshot()

    def test_a_turn_is_a_supervisor_message_its_records_the_steps(self):
        snap = self.run_turn("hello", "c1")
        self.assertEqual(snap["state"], "completed", snap["error"])
        self.assertTrue(snap["output"].startswith("fake: ") and snap["output"].endswith("hello"), snap["output"])
        self.assertEqual([e["kind"] for e in snap["events"]][:2], ["tool-use", "tool-result"])
        again = self.run_turn("second", "c1")
        self.assertEqual(again["state"], "completed", again["error"])
        self.assertEqual(again["output"], "fake: second", "a later turn is the same conversation, without the system message")

    def test_a_cancel_interrupts_the_supervisor_and_the_conversation_goes_on(self):
        snap = self.run_turn("hold this", "c3", cancel=True)
        self.assertEqual(snap["state"], "canceled", snap["error"])
        after = self.run_turn("after the cancel", "c3")
        self.assertEqual(after["state"], "completed", after["error"])
        self.assertTrue(after["output"].endswith("after the cancel"), after["output"])

    def test_a_permission_request_asks_the_caller(self):
        snap = self.run_turn("needs permission", "c2", answer=[{"kind": "data", "data": {"agentidp.input": {"verdict": "approve"}}}])
        self.assertEqual(snap["state"], "completed", snap["error"])
        self.assertTrue(snap["output"].endswith("allow_once"), snap["output"])


if __name__ == "__main__":
    unittest.main()
