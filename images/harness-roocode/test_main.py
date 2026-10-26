"""Unit tests for harness-roocode's reading of Roo's stream-json. Standard library only; run from
images/harness-roocode with images/arc-shim on PYTHONPATH."""

import unittest

import main


class RooTest(unittest.TestCase):
    def test_steps(self):
        use = main.step({"type": "tool_use", "subtype": "mcp", "tool_use": {"name": "mcp_server", "input": {"raw": "{}"}}})
        self.assertEqual((use.kind, use.text, use.data["kind"]), ("tool-use", "mcp_server", "mcp"))
        result = main.step({"type": "tool_result", "subtype": "mcp", "tool_result": {"name": "mcp_server", "output": "mock-mcp-echo: hi"}})
        self.assertEqual((result.kind, result.text), ("tool-result", "mock-mcp-echo: hi"))
        self.assertIsNone(main.step({"type": "assistant", "content": "partial"}), "the answer is the turn's result, not each partial")


if __name__ == "__main__":
    unittest.main()
