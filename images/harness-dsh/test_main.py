"""Unit tests for harness-dsh's profile patch and its reading of `dsh --json`. Standard library
only; run from images/harness-dsh with images/arc-shim on PYTHONPATH."""

import json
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

    def test_outcome_and_steps(self):
        events = [{"type": "session", "sessionId": "session-1"}, {"type": "tool_call", "callId": "c", "tool": "mcp__agentidp__echo"},
                  {"type": "status", "phase": "turn_end", "reason": {"kind": "completed"}}, {"type": "final", "text": "done"}]
        self.assertEqual(main.outcome(events), ("session-1", "done"))
        self.assertEqual(main.step(events[1]).kind, "tool-use")
        with self.assertRaisesRegex(RuntimeError, "ended the turn interrupted"):
            main.outcome([{"type": "status", "phase": "turn_end", "reason": {"kind": "interrupted"}}, {"type": "final", "text": ""}])
        with self.assertRaisesRegex(RuntimeError, "without an answer"):
            main.outcome([{"type": "session", "sessionId": "s"}])


if __name__ == "__main__":
    unittest.main()
