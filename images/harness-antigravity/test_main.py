"""Tests for harness-antigravity's adapter: its model proxy (the agent's model in the CLI's path),
its settings, and turns against a fake `antigravity` in headless streaming mode: text and tool
steps, the conversation resumed by a new process, a failed turn, and a cancel by SIGINT."""

import json
import os
import pathlib
import sys
import tempfile
import textwrap
import threading
import time
import unittest
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

_TMP = tempfile.TemporaryDirectory()
os.environ["AGENTIDP_WORKSPACE"] = os.path.join(_TMP.name, "ws")
os.environ.setdefault("AGENTIDP_MODEL_BASE_URL", "http://127.0.0.1:9/v1")
os.environ.setdefault("AGENTIDP_MODEL_NAME", "m1")
os.environ["ARC_MODEL_PROXY_PORT"] = "0"
os.environ["ARC_LOCAL_MCP_PORT"] = "0"

import arc_shim  # noqa: E402
import main  # noqa: E402

# A fake `antigravity` in headless streaming mode: each stdin line is a turn. "tool" runs a tool
# step, "fail" ends in ERROR, "slow" waits for SIGINT (an INTERRUPTED result); anything else is
# answered "agy: <prompt>" in two deltas. It records its arguments and each prompt, and its
# conversation id is the one it was resumed with, or a new one.
FAKE = textwrap.dedent('''\
    #!PYTHON
    import json, os, signal, sys, time, uuid
    args = sys.argv[1:]
    conv = args[args.index("--conversation") + 1] if "--conversation" in args else str(uuid.uuid4())
    home = os.environ["HOME"]
    with open(os.path.join(home, "argv.json"), "a") as f:
        f.write(json.dumps(args) + "\\n")
    out = lambda rec: (sys.stdout.write(json.dumps(rec) + "\\n"), sys.stdout.flush())
    interrupted = []
    signal.signal(signal.SIGINT, lambda *a: interrupted.append(1))
    out({"event": "init", "conversation_id": conv, "init": {"cwd": os.getcwd(), "tools": [], "permission_mode": "always-proceed"}})
    step = lambda i, **kw: out({"event": "step_update", "step_update": {"conversation_id": conv, "step_index": i, **kw}})
    for line in sys.stdin:
        prompt = json.loads(line)["message"]["content"]
        with open(os.path.join(home, "prompts.json"), "a") as f:
            f.write(json.dumps(prompt) + "\\n")
        step(0, state="DONE", step_type="user_input")
        last = prompt.rsplit("\\n", 1)[-1]
        if last == "tool":
            step(1, state="ACTIVE", step_type="tool", tool_name="call_mcp_tool", tool_info={"name": "call_mcp_tool", "parameters": {"ToolName": "echo"}})
            step(1, state="DONE", step_type="tool", tool_name="call_mcp_tool", tool_info={"name": "call_mcp_tool", "output": "echoed"})
            step(2, state="DONE", step_type="agent_response", text_delta="after the tool")
            status, response = "SUCCESS", "after the tool"
        elif last == "fail":
            status, response = "ERROR", ""
        elif last == "slow":
            while not interrupted:
                time.sleep(0.05)
            status, response = "INTERRUPTED", ""
        else:
            step(1, state="ACTIVE", step_type="agent_response", text_delta="agy: ")
            step(1, state="DONE", step_type="agent_response", text_delta=last)
            status, response = "SUCCESS", "agy: " + last
        out({"event": "result", "result": {"conversation_id": conv, "status": status, "response": response,
                                           **({"error": "model unavailable"} if status == "ERROR" else {})}})
    ''').replace("PYTHON", sys.executable)


def lines(path: pathlib.Path) -> list:
    return [json.loads(x) for x in path.read_text().splitlines()] if path.exists() else []


class HelpersTest(unittest.TestCase):
    def test_the_model_in_a_gemini_path_is_the_agents(self):
        self.assertEqual(main.model_path("/v1beta/models/gemini-3.1-pro-preview:streamGenerateContent?alt=sse", "m1"),
                         "/v1beta/models/m1:streamGenerateContent?alt=sse")
        self.assertEqual(main.model_path("/v1beta/models", "m1"), "/v1beta/models")

    def test_an_event_streams_comments_are_dropped(self):
        # The guardian keeps a held call alive with comments, which the CLI's parser refuses.
        stream = [b": held for approval\n", b"\n", b": held\n", b"\n", b"data: {\"a\": 1}\n", b": note\n", b"\n", b"data: {}\n"]
        self.assertEqual(list(main.without_comments(stream)), [b'data: {"a": 1}\n\n', b"data: {}\n"])

    def test_a_tool_response_in_a_model_content_moves_to_a_user_content(self):
        # The router's Gemini translation reads a functionResponse only in a user content: one in
        # a model content reached a non-Gemini model as an empty assistant message, its result lost.
        call = {"functionCall": {"name": "call_mcp_tool", "args": {}}}
        response = {"functionResponse": {"name": "call_mcp_tool", "response": {"output": "echoed"}}}
        body = json.dumps({"contents": [{"role": "user", "parts": [{"text": "hi"}]},
                                        {"role": "model", "parts": [call]},
                                        {"role": "model", "parts": [response]},
                                        {"role": "model", "parts": [{"text": "so"}, call, response]}]}).encode()
        self.assertEqual(json.loads(main.user_tool_responses(body))["contents"],
                         [{"role": "user", "parts": [{"text": "hi"}]},
                          {"role": "model", "parts": [call]},
                          {"role": "user", "parts": [response]},
                          {"role": "model", "parts": [{"text": "so"}, call]},
                          {"role": "user", "parts": [response]}])
        for unchanged in (b'{"contents":[]}', b"not json", json.dumps({"contents": [{"role": "user", "parts": [response]}]}).encode()):
            self.assertIs(main.user_tool_responses(unchanged), unchanged)

    def test_the_settings_name_the_gemini_provider_and_the_tools(self):
        home = pathlib.Path(_TMP.name, "settings-home")
        main.settings(home, "http://127.0.0.1:4011/mcp")
        self.assertEqual(json.loads((home / ".gemini/antigravity-cli/settings.json").read_text()), {"modelProvider": "gemini"})
        self.assertEqual(json.loads((home / ".gemini/config/mcp_config.json").read_text()),
                         {"mcpServers": {main.SERVER: {"serverUrl": "http://127.0.0.1:4011/mcp"}}})
        main.settings(home, "")
        self.assertEqual(json.loads((home / ".gemini/config/mcp_config.json").read_text()), {"mcpServers": {}})

    def test_the_model_proxy_rewrites_the_path_and_streams_the_answer(self):
        seen = []

        class Upstream(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                seen.append((self.path, self.headers.get("x-goog-api-key"), self.rfile.read(int(self.headers["Content-Length"]))))
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.end_headers()
                self.wfile.write(b"data: {}\n\n")
        upstream = ThreadingHTTPServer(("127.0.0.1", 0), Upstream)
        threading.Thread(target=upstream.serve_forever, daemon=True).start()
        self.addCleanup(upstream.shutdown)
        proxy = main.ModelProxy("m1")
        proxy.upstreams["k1"] = f"http://127.0.0.1:{upstream.server_address[1]}/s/abc"
        req = urllib.request.Request(proxy.url("k1") + "/v1beta/models/gemini-3.1-pro-preview:streamGenerateContent?alt=sse",
                                     b'{"contents":[]}', {"x-goog-api-key": "placeholder", "Content-Type": "application/json"})
        with urllib.request.urlopen(req) as resp:
            self.assertEqual(resp.read(), b"data: {}\n\n")
        self.assertEqual(seen, [("/s/abc/v1beta/models/m1:streamGenerateContent?alt=sse", "placeholder", b'{"contents":[]}')])
        with self.assertRaises(urllib.error.HTTPError) as refused:
            urllib.request.urlopen(proxy.url("unknown") + "/v1beta/models/x:generateContent")
        refused.exception.close()
        self.assertEqual(refused.exception.code, 404)


class TurnTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        bindir = pathlib.Path(_TMP.name, "bin")
        bindir.mkdir(exist_ok=True)
        fake = bindir / "antigravity"
        fake.write_text(FAKE)
        fake.chmod(0o755)
        os.environ["PATH"] = f"{bindir}{os.pathsep}{os.environ['PATH']}"
        cls.adapter = main.AntigravityAdapter(arc_shim.Runtime.from_env("be brief"))

    def turn(self, prompt, context="ctx", task=None):
        arc_shim._current.task = task
        try:
            events = list(self.adapter.reply_stream(prompt, [], "s1", context))
        finally:
            arc_shim._current.task = None
        return events, "".join(e.text for e in events if e.kind == "text")

    def test_a_turn_streams_text_and_tool_steps_and_the_conversation_resumes(self):
        _, out = self.turn("hello", context="c-resume")
        self.assertEqual(out, "agy: hello")
        events, out = self.turn("tool", context="c-resume")
        self.assertEqual(out, "after the tool")
        self.assertEqual([(e.kind, e.text) for e in events if e.kind != "text"],
                         [("tool-use", "call_mcp_tool"), ("tool-result", "echoed")])
        prompts = lines(main.HOME / "prompts.json")
        self.assertIn("be brief\n\nhello", prompts, "the system message opens the conversation")
        self.assertIn("tool", prompts, "and only the first prompt")
        # A new process (the old one gone) resumes the conversation by its id.
        conv = self.adapter._conversations.get("c-resume", "")
        conv.close()
        conv.proc.wait()
        _, out = self.turn("again", context="c-resume")
        self.assertEqual(out, "agy: again")
        argv = lines(main.HOME / "argv.json")[-1]
        self.assertEqual(argv[argv.index("--conversation") + 1], conv.conversation)
        self.assertIn("--dangerously-skip-permissions", argv)

    def test_a_failed_turn_fails_with_its_error(self):
        with self.assertRaisesRegex(RuntimeError, "ERROR: model unavailable"):
            self.turn("fail", context="c-fail")

    def test_a_cancel_interrupts_the_turn(self):
        task = arc_shim.Task("t-cancel", "c-cancel", "s1", "slow", "m1")
        threading.Timer(0.5, task.cancel).start()
        start = time.monotonic()
        with self.assertRaises(arc_shim.Canceled):
            self.turn("slow", context="c-cancel", task=task)
        self.assertLess(time.monotonic() - start, 5)


if __name__ == "__main__":
    unittest.main()
