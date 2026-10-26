"""Tests for harness-openwebui's adapter: its tool server connection and completion bodies, its
reading of a stream, and a turn against a fake `open-webui` (sign-in and a streamed completion)."""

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

# A fake `open-webui serve`: /health, a sign-in that answers a token, and a streamed completion
# that answers "owui: <last message>" in two chunks; it records each completion's body.
FAKE = textwrap.dedent('''\
    #!PYTHON
    import json, os, sys
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
    state = os.environ["DATA_DIR"]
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
            self.send_json({"status": True} if self.path == "/health" else {}, 200 if self.path == "/health" else 404)
        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
            if self.path == "/api/v1/auths/signin":
                return self.send_json({"token": "tok"})
            if self.path == "/api/chat/completions":
                if self.headers.get("Authorization") != "Bearer tok":
                    return self.send_json({"detail": "unauthorized"}, 401)
                with open(os.path.join(state, "completion.json"), "w") as f:
                    json.dump(body, f)
                last = body["messages"][-1]["content"]
                if last == "answer in json":
                    raw = json.dumps({"choices": [{"message": {"role": "assistant", "content": "owui-json: " + last}}]}).encode()
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(raw)))
                    self.end_headers()
                    self.wfile.write(raw)
                    return
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.end_headers()
                for piece in ("owui: ", last):
                    self.wfile.write(("data: " + json.dumps({"choices": [{"delta": {"content": piece}}]}) + "\\n\\n").encode())
                self.wfile.write(b"data: [DONE]\\n\\n")
                return
            self.send_json({}, 404)
    port = int(sys.argv[sys.argv.index("--port") + 1])
    ThreadingHTTPServer(("127.0.0.1", port), H).serve_forever()
    ''').replace("PYTHON", sys.executable)


class HelpersTest(unittest.TestCase):
    def test_the_tool_server_is_the_shims_mcp_server(self):
        (conn,) = main.tool_servers("http://127.0.0.1:4011/mcp")
        self.assertEqual((conn["type"], conn["url"], conn["info"]["id"], conn["config"]["enable"]),
                         ("mcp", "http://127.0.0.1:4011/mcp", main.TOOL_SERVER, True))
        self.assertEqual(main.tool_servers(""), [])

    def test_a_completion_offers_the_tools_natively_after_the_history(self):
        body = main.completion_body("m1", [{"role": "user", "content": "a"}, {"role": "agent", "content": "b"}], "c", "sys", True)
        self.assertEqual([m["role"] for m in body["messages"]], ["system", "user", "assistant", "user"])
        self.assertEqual((body["stream"], body["params"]["function_calling"], body["tool_ids"]),
                         (True, "native", [f"server:mcp:{main.TOOL_SERVER}"]))
        self.assertNotIn("tool_ids", main.completion_body("m1", [], "c", "", False))

    def test_a_json_completion_is_its_message(self):
        # Open WebUI answers a completion it did not stream as one JSON body.
        self.assertEqual(main.message_text({"choices": [{"message": {"role": "assistant", "content": "hi"}}]}), "hi")
        with self.assertRaises(RuntimeError):
            main.message_text({"detail": "Model not found"})
        with self.assertRaises(RuntimeError):
            main.message_text({"error": {"message": "boom"}})

    def test_a_streams_deltas_and_its_error(self):
        lines = [b'data: {"choices":[{"delta":{"content":"he"}}]}', b"", b'data: {"choices":[{"delta":{"content":"llo"}}]}', b"data: [DONE]"]
        self.assertEqual("".join(main.deltas(lines)), "hello")
        with self.assertRaises(RuntimeError):
            list(main.deltas([b'data: {"error":{"message":"boom"}}']))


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

    def test_a_turn_is_a_streamed_completion_with_the_conversations_history(self):
        events = list(self.adapter.reply_stream("hi", [{"role": "user", "content": "before"}, {"role": "agent", "content": "ok"}], "s1", "ctx"))
        self.assertEqual("".join(e.text for e in events if e.kind == "text"), "owui: hi")
        sent = json.loads((self.adapter.state / "completion.json").read_text())
        self.assertEqual([m["content"] for m in sent["messages"]][-3:], ["before", "ok", "hi"])
        self.assertEqual(sent["model"], "m1")

    def test_a_turn_answered_in_json_is_read_whole(self):
        events = list(self.adapter.reply_stream("answer in json", [], "s2", "ctx"))
        self.assertEqual("".join(e.text for e in events if e.kind == "text"), "owui-json: answer in json")


if __name__ == "__main__":
    unittest.main()
