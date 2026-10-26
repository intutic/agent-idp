"""Tests for harness-n8n's adapter: its credential and chat bodies, its reading of n8n's answers,
and a turn against a fake `n8n` (its import, publish and start commands, and a chat webhook)."""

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
os.environ["ARC_N8N_PORT"] = "18567"
os.environ["ARC_N8N_WORKFLOW"] = str(pathlib.Path(__file__).with_name("workflow.json"))

import arc_shim  # noqa: E402
import main  # noqa: E402

# A fake `n8n`: its import and publish commands record what they were given in N8N_USER_FOLDER;
# `start` serves the chat webhook, answering "n8n: <chatInput> (<sessionId>)".
FAKE = textwrap.dedent('''\
    #!PYTHON
    import json, os, sys
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
    state = os.environ["N8N_USER_FOLDER"]
    cmd = sys.argv[1]
    if cmd != "start":
        with open(os.path.join(state, "commands.log"), "a") as f:
            f.write(" ".join(sys.argv[1:]) + "\\n")
        sys.exit(0)
    class H(BaseHTTPRequestHandler):
        def log_message(self, *a):
            pass
        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)))
            code, reply = 200, {"data": []} if body["action"] == "loadPreviousSession" else {"output": "n8n: %s (%s)" % (body["chatInput"], body["sessionId"])}
            if body.get("chatInput") == "fail":
                # As n8n fails a run: the node's error in its log, a bare one in the answer.
                print("Error in sub-node Tools", flush=True)
                code, reply = 500, {"code": 0, "message": "Error in workflow"}
            raw = json.dumps(reply).encode()
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)
    ThreadingHTTPServer(("127.0.0.1", int(os.environ["N8N_PORT"])), H).serve_forever()
    ''').replace("PYTHON", sys.executable)


class HelpersTest(unittest.TestCase):
    def test_the_credential_is_the_platforms_model(self):
        (c,) = main.credential("http://127.0.0.1:4010/s/n8n/v1", "key")
        self.assertEqual((c["type"], c["data"]["url"], c["data"]["apiKey"]), ("openAiApi", "http://127.0.0.1:4010/s/n8n/v1", "key"))

    def test_an_answer_is_the_workflows_output_and_a_failed_run_an_error(self):
        self.assertEqual(main.answer_of({"output": "hi"}), "hi")
        with self.assertRaises(RuntimeError):
            main.answer_of({"message": "Error in workflow"})

    def test_without_tools_the_workflow_has_no_mcp_client(self):
        # n8n's MCP client fails the run when the server lists no tools.
        for with_tools, want in ((True, 5), (False, 4)):
            wf = main.workflow(with_tools)[0]
            self.assertEqual(len(wf["nodes"]), want)
            self.assertEqual("Tools" in wf["connections"], with_tools)

    def test_the_workflow_has_the_agent_its_model_memory_and_tools(self):
        wf = json.loads(pathlib.Path(__file__).with_name("workflow.json").read_text())[0]
        self.assertEqual(wf["id"], main.WORKFLOW_ID)
        kinds = {n["type"].rsplit(".", 1)[1] for n in wf["nodes"]}
        self.assertEqual(kinds, {"chatTrigger", "agent", "lmChatOpenAi", "memoryBufferWindow", "mcpClientTool"})
        model = next(n for n in wf["nodes"] if n["name"] == "Model")
        self.assertEqual(model["credentials"]["openAiApi"]["id"], main.CREDENTIAL_ID)


class TurnTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        bindir = pathlib.Path(_TMP.name, "bin")
        bindir.mkdir(exist_ok=True)
        fake = bindir / "n8n"
        fake.write_text(FAKE)
        fake.chmod(0o755)
        os.environ["PATH"] = f"{bindir}{os.pathsep}{os.environ['PATH']}"
        cls.adapter = main.N8nAdapter(arc_shim.Runtime.from_env(""))

    @classmethod
    def tearDownClass(cls):
        cls.adapter._stop()

    def test_a_turn_is_a_chat_message_its_session_the_conversation(self):
        out = self.adapter.reply("hello", [], "s1", "ctx")
        self.assertEqual(out, f"n8n: hello ({arc_shim.state_key('ctx' + chr(0) + 's1')})")
        commands = (self.adapter.state / "commands.log").read_text()
        self.assertIn("import:credentials", commands)
        self.assertIn("import:workflow", commands)
        self.assertIn(f"publish:workflow --id={main.WORKFLOW_ID}", commands)
        cred = json.loads((self.adapter.state / "credential.json").read_text())
        self.assertTrue(cred[0]["data"]["url"].endswith("/s/n8n/v1"), "the credential's URL is the proxy's n8n name")
        self.assertEqual(self.adapter.reply("again", [], "s1", "ctx")[:12], "n8n: again (", "n8n stays up between turns")
        imported = json.loads((self.adapter.state / "workflow.json").read_text())[0]
        self.assertNotIn("Tools", [n["name"] for n in imported["nodes"]], "an agent with no tools gets no MCP client")

    def test_a_failed_run_names_n8ns_error(self):
        with self.assertRaises(RuntimeError) as failed:
            self.adapter.reply("fail", [], "s2", "ctx")
        self.assertIn("Error in sub-node Tools", str(failed.exception))

    def test_tools_a_task_adds_restart_n8n_with_its_mcp_client(self):
        self.adapter.reply("before", [], "s3", "ctx")
        first = self.adapter.proc
        bound, arc_shim.bound_tools = arc_shim.bound_tools, lambda rt: ["a tool"]
        arc_shim._tools_generation += 1
        try:
            self.assertTrue(self.adapter.reply("after", [], "s3", "ctx").startswith("n8n: after"))
        finally:
            arc_shim.bound_tools = bound
        self.assertIsNot(self.adapter.proc, first, "n8n was started again")
        imported = json.loads((self.adapter.state / "workflow.json").read_text())[0]
        self.assertIn("Tools", [n["name"] for n in imported["nodes"]])


if __name__ == "__main__":
    unittest.main()
