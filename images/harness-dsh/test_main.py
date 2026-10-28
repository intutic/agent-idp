"""Unit tests for harness-dsh's profile patch and its reading of `dsh --json`. Standard library
only; run from images/harness-dsh with images/arc-shim on PYTHONPATH."""

import http.server
import json
import os
import pathlib
import shutil
import subprocess
import threading
import unittest

import main


class DshTest(unittest.TestCase):
    def test_patch(self):
        entries = json.loads(main.patch("http://127.0.0.1:4010/s/k/v1", "m1", ""))
        ids = [e.get("id") for e in entries]
        self.assertEqual(ids, ["llm-pi-ai", "agent-default-model", "session-telemetry-otel"], "no tools bound, no MCP client")
        provider = entries[0]["config"]["providers"]["agentidp"]
        self.assertEqual((provider["baseURL"], provider["api"], provider["models"]), ("http://127.0.0.1:4010/s/k/v1", "openai-completions", [{"id": "m1"}]))
        self.assertTrue(entries[2]["disabled"], "session telemetry off: the sandbox has no route out")
        with_tools = json.loads(main.patch("http://x/v1", "m1", "http://127.0.0.1:9/mcp"))
        mcp = with_tools[-1]["insert"][0]
        self.assertEqual((mcp["name"], mcp["config"]["url"]), ("@deepseek-ai/dsh-mcp-client", "http://127.0.0.1:9/mcp"),
                         "a new plugin goes in through an insert")
        gated = json.loads(main.patch("http://x/v1", "m1", "", gated=True))
        self.assertEqual(gated[-1]["insert"][0]["name"], main.GATE_PLUGIN, "the gate plugin, when the gates cover dsh's own tools")

    def test_outcome_and_steps(self):
        events = [{"type": "session", "sessionId": "session-1"}, {"type": "tool_call", "callId": "c", "tool": "mcp__agentidp__echo"},
                  {"type": "status", "phase": "turn_end", "reason": {"kind": "completed"}}, {"type": "final", "text": "done"}]
        self.assertEqual(main.outcome(events), ("session-1", "done"))
        self.assertEqual(main.step(events[1]).kind, "tool-use")
        with self.assertRaisesRegex(RuntimeError, "ended the turn interrupted"):
            main.outcome([{"type": "status", "phase": "turn_end", "reason": {"kind": "interrupted"}}, {"type": "final", "text": ""}])
        with self.assertRaisesRegex(RuntimeError, "without an answer"):
            main.outcome([{"type": "session", "sessionId": "s"}])



# Drives agentidp-gate.mjs's tools/pre-execute listener with a fake Cordis context: the result of
# each call, given the gate's answer.
_DRIVER = """
import plugin from %s
let listener
plugin.apply({ on: (event, fn) => { if (event === 'tools/pre-execute') listener = fn } })
const out = []
for (const name of ['bash', 'read']) out.push(await listener({ name, arguments: { command: 'ls' } }, async () => ({ kind: 'allow' })))
console.log(JSON.stringify(out))
"""


@unittest.skipUnless(shutil.which("node"), "node is not installed")
class GatePluginTest(unittest.TestCase):
    def run_plugin(self, url):
        plugin = json.dumps((pathlib.Path(__file__).parent / "agentidp-gate.mjs").resolve().as_uri())
        env = dict(os.environ, AGENTIDP_INTUTIC_GATE_URL=url, AGENTIDP_INTUTIC_SESSION="s1")
        out = subprocess.run(["node", "--input-type=module", "-e", _DRIVER % plugin], env=env, capture_output=True, text=True, timeout=60)
        self.assertEqual(out.returncode, 0, out.stderr)
        return json.loads(out.stdout)

    def test_the_gate_decides(self):
        asked = []

        class Gate(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                asked.append(req)
                answer = {"allowed": True} if req["tool"] == "read" else {"allowed": False, "message": "HELD: bash"}
                body = json.dumps(answer).encode()
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass

        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Gate)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            out = self.run_plugin(f"http://127.0.0.1:{server.server_port}/check")
        finally:
            server.shutdown()
        self.assertEqual(out, [{"kind": "deny", "reason": "HELD: bash"}, {"kind": "allow"}], "a refusal denies; an allowed call goes on")
        self.assertEqual(asked[0], {"tool": "bash", "input": {"command": "ls"}, "session": "s1"})

    def test_an_unreachable_gate_denies(self):
        out = self.run_plugin("http://127.0.0.1:9/check")
        self.assertEqual([o["kind"] for o in out], ["deny", "deny"])
        self.assertIn("could not be reached", out[0]["reason"])


if __name__ == "__main__":
    unittest.main()
