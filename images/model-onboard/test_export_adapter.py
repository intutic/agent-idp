"""Tests for export_adapter.py: it picks the newest saved adapter."""
import os
import pathlib
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(__file__))
import export_adapter  # noqa: E402


class NewestAdapter(unittest.TestCase):
    def test_picks_newest_and_none_when_empty(self):
        with tempfile.TemporaryDirectory() as d:
            self.assertIsNone(export_adapter.newest_adapter(d))
            for i, step in enumerate(("step-1", "step-2")):
                a = pathlib.Path(d, "checkpoints", "run", "weights", "lora", step)
                a.mkdir(parents=True)
                f = a / "adapter_model.safetensors"
                f.write_bytes(b"x")
                os.utime(f, (1000 + i, 1000 + i))
            self.assertEqual(export_adapter.newest_adapter(d).name, "step-2")


if __name__ == "__main__":
    unittest.main()
