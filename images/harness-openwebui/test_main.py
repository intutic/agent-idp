"""Tests for harness-openwebui's adapter: its tool server connection and completion bodies, its
reading of a chat's answer, and turns against a fake `open-webui` (sign-in, a completion run as a
chat task, the chat polled for its answer, the task stopped)."""

import json
import os
import pathlib
import sys
import tempfile
import textwrap
import unittest

_TMP = tempfile.TemporaryDirectory()
os.environ["AGENTIDP_WORKSPACE"] = os.path.join(_TMP.name, "ws")
os.environ.setdefault("AGENTIDP_MODEL_BASE_URL", "http://127.0.0.1:9/v1")
os.environ.setdefault("AGENTIDP_MODEL_NAME", "m1")
os.environ["ARC_MODEL_PROXY_PORT"] = "0"
os.environ["ARC_LOCAL_MCP_PORT"] = "0"
os.environ["ARC_OPENWEBUI_PORT"] = "18591"

import arc_shim  # noqa: E402
import main  # noqa: E402

# A fake `open-webui serve`: /health, a sign-in that answers a token, and a completion run as a
# chat task whose answer, "owui: <last message>", arrives over two polls of the chat. It records
# each completion's body and each stopped task; "fail" answers an error, "vanish" ends the run
# without an answer and "hang" never ends it.
FAKE = textwrap.dedent('''\
    #!PYTHON
    import json, os, sys
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
    state = os.environ["DATA_DIR"]
    runs = {}
    def output(text):
        return [{"type": "message", "content": [{"type": "output_text", "text": text}]}]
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
        def do_GET(self):
            if self.path == "/health":
                return self.send_json({"status": True})
            if self.path.startswith("/api/v1/chats/"):
                run = runs[self.path.rsplit("/", 1)[1]]
                run["polls"] += 1
                last, message = run["last"], {"id": run["message_id"]}
                if last == "fail":
                    message["error"] = {"content": "the model is gone"}
                elif last == "hang" or (last != "vanish" and run["polls"] == 1):
                    message.update(done=False, output=output("owui: "))
                elif last != "vanish":
                    message.update(done=True, output=output("owui: " + last))
                return self.send_json({"chat": {"history": {"messages": {run["message_id"]: message}}}})
            if self.path.startswith("/api/tasks/chat/"):
                run = runs[self.path.rsplit("/", 1)[1]]
                return self.send_json({"task_ids": [] if run["last"] == "vanish" else ["t-" + run["message_id"]]})
            self.send_json({}, 404)
        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
            if self.path == "/api/v1/auths/signin":
                return self.send_json({"token": "tok"})
            if self.headers.get("Authorization") != "Bearer tok":
                return self.send_json({"detail": "unauthorized"}, 401)
            if self.path == "/api/chat/completions":
                with open(os.path.join(state, "completion.json"), "w") as f:
                    json.dump(body, f)
                chat_id = "c" + str(len(runs))
                runs[chat_id] = {"last": body["messages"][-1]["content"], "message_id": body["id"], "polls": 0}
                return self.send_json({"status": True, "task_ids": ["t-" + body["id"]], "chat_id": chat_id})
            if self.path.startswith("/api/tasks/stop/"):
                with open(os.path.join(state, "stopped"), "a") as f:
                    f.write(self.path.rsplit("/", 1)[1] + "\\n")
                return self.send_json({"status": True})
            self.send_json({}, 404)
    port = int(sys.argv[sys.argv.index("--port") + 1])
    ThreadingHTTPServer(("127.0.0.1", port), H).serve_forever()
    ''').replace("PYTHON", sys.executable)


def message(text="", done=False, error=None):
    m = {"done": done, "output": [{"type": "message", "content": [{"type": "output_text", "text": text}]}]}
    if error is not None:
        m["error"] = error
    return {"chat": {"history": {"messages": {"m1": m}}}}


class HelpersTest(unittest.TestCase):
    def test_the_tool_server_is_the_shims_mcp_server(self):
        (conn,) = main.tool_servers("http://127.0.0.1:4011/mcp")
        self.assertEqual((conn["type"], conn["url"], conn["info"]["id"], conn["config"]["enable"]),
                         ("mcp", "http://127.0.0.1:4011/mcp", main.TOOL_SERVER, True))
        self.assertEqual(main.tool_servers(""), [])

    def test_a_completion_is_a_new_chat_offering_the_tools_natively_after_the_history(self):
        body = main.completion_body("m1", [{"role": "user", "content": "a"}, {"role": "agent", "content": "b"}], "c", "sys", True, "m-1")
        self.assertEqual([m["role"] for m in body["messages"]], ["system", "user", "assistant", "user"])
        self.assertEqual((body["stream"], body["params"]["function_calling"], body["tool_ids"]),
                         (True, "native", [f"server:mcp:{main.TOOL_SERVER}"]))
        # Only a run naming its chat (a new one: no parent), message and session runs tools.
        self.assertIsNone(body["parent_id"])
        self.assertEqual((body["id"], body["user_message"]["content"]), ("m-1", "c"))
        self.assertTrue(body["session_id"])
        self.assertNotIn("tool_ids", main.completion_body("m1", [], "c", "", False, "m-1"))

    def test_the_answer_is_the_text_of_the_messages_output(self):
        self.assertEqual(main.answer(message("hel"), "m1"), ("hel", False))
        self.assertEqual(main.answer(message("hello", done=True), "m1"), ("hello", True))
        out = [{"type": "function_call", "name": "echo"}, {"type": "message", "content": [{"type": "output_text", "text": "a"}]},
               {"type": "function_call_output"}, {"type": "message", "content": [{"type": "output_text", "text": "b"}]}]
        self.assertEqual(main.output_text(out), "a\nb")
        self.assertEqual(main.answer({}, "m1"), ("", False))
        with self.assertRaises(RuntimeError):
            main.answer(message(error={"content": "boom"}), "m1")


class EnvTest(unittest.TestCase):
    def test_the_secret_key_is_kept_in_the_workspace(self):
        # Open WebUI writes a generated key beside its working directory otherwise (/app: not the
        # harness user's to write), and a new key at each start would sign out its own token.
        adapter = main.OpenWebUIAdapter(arc_shim.Runtime.from_env(""))
        first = adapter._env()
        self.assertTrue(first["WEBUI_SECRET_KEY"])
        self.assertEqual(adapter._env()["WEBUI_SECRET_KEY"], first["WEBUI_SECRET_KEY"])
        key_file = pathlib.Path(first["WEBUI_SECRET_KEY_FILE"])
        self.assertTrue(key_file.is_relative_to(adapter.state))
        self.assertEqual(oct(key_file.stat().st_mode & 0o777), "0o600")


class TurnTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        bindir = pathlib.Path(_TMP.name, "bin")
        bindir.mkdir(exist_ok=True)
        fake = bindir / "open-webui"
        fake.write_text(FAKE)
        fake.chmod(0o755)
        os.environ["PATH"] = f"{bindir}{os.pathsep}{os.environ['PATH']}"
        cls.adapter = main.OpenWebUIAdapter(arc_shim.Runtime.from_env(""))

    @classmethod
    def tearDownClass(cls):
        cls.adapter._stop()

    def test_a_turn_is_a_chat_run_polled_for_its_answer(self):
        events = list(self.adapter.reply_stream("hi", [{"role": "user", "content": "before"}, {"role": "agent", "content": "ok"}], "s1", "ctx"))
        self.assertEqual([e.text for e in events if e.kind == "text"], ["owui: ", "hi"])
        sent = json.loads((self.adapter.state / "completion.json").read_text())
        self.assertEqual([m["content"] for m in sent["messages"]][-3:], ["before", "ok", "hi"])
        self.assertEqual(sent["model"], "m1")

    def test_a_run_with_an_error_fails_the_turn_and_is_stopped(self):
        with self.assertRaisesRegex(RuntimeError, "the model is gone"):
            list(self.adapter.reply_stream("fail", [], "s2", "ctx"))
        sent = json.loads((self.adapter.state / "completion.json").read_text())
        self.assertIn("t-" + sent["id"], (self.adapter.state / "stopped").read_text().split())

    def test_a_run_that_ends_without_an_answer_fails_the_turn(self):
        with self.assertRaisesRegex(RuntimeError, "without an answer"):
            list(self.adapter.reply_stream("vanish", [], "s3", "ctx"))

    def test_a_cancel_stops_the_run(self):
        task = arc_shim.Task("t-cancel", "ctx", "s4", "hang", "m1")
        arc_shim._current.task = task
        try:
            turn = self.adapter.reply_stream("hang", [], "s4", "ctx")
            self.assertEqual(next(turn).text, "owui: ")
            task.cancel_requested = True
            with self.assertRaises(arc_shim.Canceled):
                list(turn)
        finally:
            arc_shim._current.task = None
        sent = json.loads((self.adapter.state / "completion.json").read_text())
        self.assertIn("t-" + sent["id"], (self.adapter.state / "stopped").read_text().split())


if __name__ == "__main__":
    unittest.main()
