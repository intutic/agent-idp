"""Unit tests for harness-cline's reading of `cline --json`. Standard library only; run from
images/harness-cline with images/arc-shim on PYTHONPATH."""

import json
import pathlib
import tempfile
import unittest

import arc_shim
import main


def line(**doc) -> str:
    return json.dumps(doc)


class ClineTest(unittest.TestCase):
    def test_turn_text(self):
        with tempfile.TemporaryDirectory() as d:
            transcript = arc_shim.Transcript(pathlib.Path(d) / "transcript.jsonl")
            self.assertEqual(main.turn_text("fix the tests", transcript), "fix the tests")
            self.assertEqual(main.turn_text("hello", transcript), "hello\n", "Cline reads one bare word as a command")
            transcript.append("hi", "hello")
            text = main.turn_text("and now?", arc_shim.Transcript(pathlib.Path(d) / "transcript.jsonl"))
            self.assertIn("User: hi\nYou: hello", text, "the conversation so far, from the workspace")
            self.assertTrue(text.endswith("and now?"))

    def test_steps(self):
        use = main.step(line(type="agent_event", event={"type": "content_start", "contentType": "tool", "toolName": "agentidp__echo",
                                                        "toolCallId": "t1", "input": {"text": "x"}}))
        self.assertEqual((use.kind, use.text), ("tool-use", "agentidp__echo"))
        done = main.step(line(type="agent_event", event={"type": "content_end", "contentType": "tool", "toolCallId": "t1", "error": "boom"}))
        self.assertEqual((done.kind, done.text, done.data["status"]), ("tool-result", "boom", "failed"))
        self.assertIsNone(main.step(line(type="agent_event", event={"type": "content_start", "contentType": "text", "text": "hi"})),
                          "the answer is run_result's, not each text chunk's")
        self.assertIsNone(main.step("not json"))

    def test_a_run_its_hook_stopped(self):
        # Cline 3.0.73's output when a PreToolUse hook refused the run's tool call.
        out = "\n".join(json.dumps(d) for d in [
            {"type": "hook_event", "hookEventName": "agent_start"},
            {"type": "hook_event", "hookEventName": "tool_call"},
            {"type": "hook_event", "hookEventName": "agent_error"},
            {"type": "run_result", "finishReason": "aborted", "text": ""},
            {"type": "run_aborted", "reason": "external_abort", "message": "aborted by another client"}])
        self.assertEqual(main.result(out), main.HOOK_STOPPED)
        with self.assertRaisesRegex(RuntimeError, "cline finished aborted"):
            main.result(out, cancelled=True)  # the platform's own cancel
        ran = out.replace('"agent_error"}', '"tool_result"}')
        with self.assertRaisesRegex(RuntimeError, "cline finished aborted"):
            main.result(ran)  # the tool ran: no hook stopped it

    def test_result(self):
        self.assertEqual(main.result(line(type="run_result", finishReason="completed", text="done")), "done")
        with self.assertRaisesRegex(RuntimeError, "finished error: getaddrinfo"):
            main.result(line(type="run_result", finishReason="error", text="getaddrinfo ETIMEOUT api.example.com"))
        with self.assertRaisesRegex(RuntimeError, "without a result"):
            main.result(line(type="error", message="JSON output mode requires a prompt"))


if __name__ == "__main__":
    unittest.main()
