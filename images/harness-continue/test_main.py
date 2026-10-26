"""Unit tests for harness-continue's config and its reading of `cn -p --format json`. Standard
library only; run from images/harness-continue with images/arc-shim on PYTHONPATH."""

import json
import unittest

import arc_shim
import main


class ContinueTest(unittest.TestCase):
    def test_config(self):
        rt = arc_shim.Runtime.from_env("")
        rt.model_base_url, rt.model_name = "http://guardian:4000/v1", "m1"
        doc = json.loads(main.config(rt, "s1"))
        model = doc["models"][0]
        self.assertEqual((model["provider"], model["apiBase"], model["model"]), ("openai", "http://guardian:4000/v1", "m1"))
        self.assertEqual(model["requestOptions"]["headers"], rt.model_headers("s1"), "the session header on every call")
        self.assertNotIn("mcpServers", doc, "no tools bound, no MCP server")

    def test_result(self):
        self.assertEqual(main.result('{"response":"done","status":"success"}\n'), "done")
        with self.assertRaisesRegex(RuntimeError, "ended the turn error"):
            main.result('{"response":"","status":"error"}')
        with self.assertRaisesRegex(RuntimeError, "no JSON"):
            main.result("Error: no model\n")


if __name__ == "__main__":
    unittest.main()
