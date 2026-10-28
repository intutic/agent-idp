"""Tests for harness-devin's adapter: its helpers, and turns against a fake of Devin's v3 API: an
answer, a later turn in the same session, the ids kept across a restart, the mode, a session that
ends or stops, one that waits for an approval, and a cancel."""

import os
import tempfile
import threading
import unittest

_TMP = tempfile.TemporaryDirectory()
os.environ["AGENTIDP_WORKSPACE"] = os.path.join(_TMP.name, "ws")
os.environ.setdefault("AGENTIDP_MODEL_BASE_URL", "https://api.devin.ai")
os.environ.setdefault("AGENTIDP_MODEL_NAME", "fast")
os.environ["ARC_MODEL_PROXY_PORT"] = "0"
os.environ["ARC_LOCAL_MCP_PORT"] = "0"
os.environ["DEVIN_POLL_SECONDS"] = "0.01"

import arc_shim  # noqa: E402
import main  # noqa: E402

ORG = "/v3/organizations/org-test/sessions"


class FakeDevin:
    """Devin's v3 API, as the adapter calls it. A session answers a user message on the next read:
    "slow" is never answered, "fail" ends the session with an error, "approval" waits for an
    action's approval, "broke" suspends it for credits; anything else is echoed."""

    def __init__(self):
        self.calls, self.sessions, self.seq = [], {}, 0

    def _event(self):
        self.seq += 1
        return f"evt-{self.seq}"

    def _say(self, s, source, text):
        s["messages"].append({"event_id": self._event(), "source": source, "message": text, "created_at": self.seq})

    def _pending(self, s):
        """The session's answer to its last user message, when it has none yet."""
        if s["pending"] is None:
            return
        text, s["pending"] = s["pending"], None
        last = text.rsplit("\n", 1)[-1]
        if last == "slow":
            s["pending"], s["detail"] = text, "working"
        elif last == "fail":
            s["status"], s["detail"] = "error", "error"
        elif last == "approval":
            s["detail"] = "waiting_for_approval"
        elif last == "broke":
            s["status"], s["detail"] = "suspended", "out_of_credits"
        else:
            self._say(s, "devin", "echo: " + last)
            s["status"], s["detail"] = "running", "waiting_for_user"

    def call(self, method, path, headers, body=None, query=None):
        self.calls.append((method, path, headers, body))
        if path == "/v3/self":
            return {"principal_type": "service_user", "service_user_id": "su", "service_user_name": "x", "org_id": "org-test"}
        if method == "POST" and path == ORG:
            sid = f"devin-{len(self.sessions) + 1}"
            s = {"status": "running", "detail": "working", "messages": [], "pending": body["prompt"]}
            self.sessions[sid] = s
            self._say(s, "user", body["prompt"])
            return {"session_id": sid, "url": f"https://app.devin.ai/sessions/{sid}", "status": "new"}
        sid = path.removeprefix(ORG + "/").split("/")[0]
        s = self.sessions[sid]
        if path.endswith("/messages") and method == "POST":
            self._say(s, "user", body["message"])
            s["pending"], s["detail"] = body["message"], "working"
            if s["status"] == "suspended" and s["detail"] != "out_of_credits":
                s["status"] = "running"
            return {"session_id": sid}
        if path.endswith("/messages"):
            self._pending(s)
            return {"items": list(s["messages"]), "has_next_page": False, "end_cursor": None}
        if method == "DELETE":
            s["status"], s["detail"] = "exit", None
            return {"session_id": sid}
        return {"session_id": sid, "status": s["status"], "status_detail": s["detail"], "url": f"https://app.devin.ai/sessions/{sid}"}


def adapter(client):
    a = main.DevinAdapter.__new__(main.DevinAdapter)
    arc_shim.Adapter.__init__(a, arc_shim.Runtime.from_env(main.SYSTEM_MESSAGE))
    a.client = client
    a.state = main.State(main.WORKSPACE / ".arc" / "devin" / "state.json")
    a._conversation_locks = {}
    return a


def run(a, prompt, history=(), context="ctx", task=None):
    arc_shim._current.task = task
    try:
        events = list(a.reply_stream(prompt, list(history), "s1", context))
    finally:
        arc_shim._current.task = None
    return "".join(e.text for e in events if e.kind == "text")


class HelpersTest(unittest.TestCase):
    def test_the_api_base_is_the_model_base_url(self):
        self.assertEqual(main.api_base("https://api.devin.ai/"), "https://api.devin.ai")
        self.assertEqual(main.api_base(""), "https://api.devin.ai")

    def test_a_session_id_in_a_path_has_the_devin_prefix(self):
        self.assertEqual(main.devin_id("abc"), "devin-abc")
        self.assertEqual(main.devin_id("devin-abc"), "devin-abc")

    def test_a_new_sessions_prompt_carries_the_system_message_and_the_conversation(self):
        self.assertEqual(main.first_prompt("q", "", []), "q")
        p = main.first_prompt("q", "sys", [{"role": "user", "content": "a"}, {"role": "agent", "content": "b"}])
        self.assertEqual(p, "sys\n\nThe conversation so far:\nUser: a\nAssistant: b\n\nq")

    def test_the_model_is_devins_mode_when_it_names_one(self):
        self.assertEqual(main.session_spec("q", "fast", "c")["devin_mode"], "fast")
        self.assertNotIn("devin_mode", main.session_spec("q", "devin", "c"))


class TurnTest(unittest.TestCase):
    def setUp(self):
        state = main.WORKSPACE / ".arc" / "devin" / "state.json"
        if state.exists():
            state.unlink()

    def test_a_turn_is_devins_answer_and_the_session_outlives_a_restart(self):
        devin = FakeDevin()
        self.assertEqual(run(adapter(devin), "hi"), "echo: hi")
        self.assertEqual(run(adapter(devin), "again"), "echo: again")  # a restarted sandbox
        creates = [c for c in devin.calls if c[0] == "POST" and c[1] == ORG]
        self.assertEqual(len(creates), 1)
        self.assertEqual(creates[0][3]["devin_mode"], "fast")
        self.assertTrue(creates[0][3]["prompt"].startswith(main.SYSTEM_MESSAGE))
        sent = [c for c in devin.calls if c[0] == "POST" and c[1].endswith("/messages")]
        self.assertEqual(sent[0][3], {"message": "again"})
        self.assertEqual(sum(1 for c in devin.calls if c[1] == "/v3/self"), 1, "the organization is kept")
        # Every call carries the turn's session (ARC-11): the gateway meters by it.
        self.assertTrue(all(c[2] == {arc_shim.SESSION_HEADER: "s1"} for c in devin.calls))

    def test_each_conversation_has_its_own_session(self):
        devin = FakeDevin()
        run(adapter(devin), "one", context="a")
        run(adapter(devin), "two", context="b")
        self.assertEqual(len(devin.sessions), 2)

    def test_a_session_that_ends_fails_the_turn_and_is_forgotten(self):
        devin = FakeDevin()
        with self.assertRaisesRegex(main.DevinError, "ended \\(error"):
            run(adapter(devin), "fail")
        self.assertEqual(run(adapter(devin), "hi"), "echo: hi")
        self.assertEqual(len(devin.sessions), 2, "a new session after the one that ended")

    def test_a_session_suspended_for_credits_fails_the_turn(self):
        with self.assertRaisesRegex(main.DevinError, "suspended: out_of_credits"):
            run(adapter(FakeDevin()), "broke")

    def test_a_session_waiting_for_an_approval_ends_the_turn_with_its_url(self):
        out = run(adapter(FakeDevin()), "approval")
        self.assertIn("approved: https://app.devin.ai/sessions/devin-1", out)

    def test_a_cancel_terminates_the_session(self):
        devin = FakeDevin()
        task = arc_shim.Task("t-cancel", "ctx", "s1", "slow", "m")
        threading.Timer(0.2, task.cancel).start()
        with self.assertRaises(arc_shim.Canceled):
            run(adapter(devin), "slow", task=task)
        self.assertIn(("DELETE", ORG + "/devin-1"), [(c[0], c[1]) for c in devin.calls])
        self.assertEqual(run(adapter(devin), "hi"), "echo: hi")
        self.assertEqual(len(devin.sessions), 2)


if __name__ == "__main__":
    unittest.main()
