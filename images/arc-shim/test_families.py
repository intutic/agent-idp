"""Unit tests for the protocol-family adapters (arc_acp, arc_codex, arc_claude) against fake CLIs
that speak each protocol: a turn's steps map to TaskEvents, a cancel reaches the CLI its own way,
and a conversation keeps its process and resumes its session. Standard library only."""

import os
import socket
import pathlib
import stat
import sys
import tempfile
import textwrap
import threading
import time
import unittest

import arc_shim

FAKE_ACP = r'''
import json, os, sys, threading
session = "acp-1"
cancelled = threading.Event()
def send(m): sys.stdout.write(json.dumps(m) + "\n"); sys.stdout.flush()
def update(u): send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": session, "update": u}})
for line in sys.stdin:
    m = json.loads(line)
    method, rid, p = m.get("method"), m.get("id"), m.get("params") or {}
    if method == "initialize":
        send({"jsonrpc": "2.0", "id": rid, "result": {"protocolVersion": 1, "agentCapabilities": {"loadSession": True}}})
    elif method in ("session/new", "session/load"):
        send({"jsonrpc": "2.0", "id": rid, "result": {"sessionId": session} if method == "session/new" else None})
    elif method == "session/cancel":
        cancelled.set()
    elif method == "session/prompt":
        text = p["prompt"][0]["text"]
        if text.endswith("what were you started with?"):
            config = os.path.join(os.environ["HOME"], ".fake", "config.json")
            seen = {"home": os.environ["HOME"], "argv": sys.argv[1:], "anthropic": os.environ.get("ANTHROPIC_BASE_URL"),
                    "config": json.load(open(config)) if os.path.exists(config) else None}
            update({"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": json.dumps(seen)}})
            send({"jsonrpc": "2.0", "id": rid, "result": {"stopReason": "end_turn"}})
            continue
        def run(rid=rid, text=text):
            update({"sessionUpdate": "agent_thought_chunk", "content": {"type": "text", "text": "thinking"}})
            update({"sessionUpdate": "tool_call", "toolCallId": "t1", "title": "read file", "kind": "read", "rawInput": {"path": "x"}})
            update({"sessionUpdate": "tool_call_update", "toolCallId": "t1", "status": "completed",
                    "content": [{"type": "content", "content": {"type": "text", "text": "file body"}}]})
            if "slow" in text:
                cancelled.wait(20)
                send({"jsonrpc": "2.0", "id": rid, "result": {"stopReason": "cancelled"}})
                return
            update({"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": "acp says: " + text}})
            send({"jsonrpc": "2.0", "id": rid, "result": {"stopReason": "end_turn"}})
        threading.Thread(target=run).start()
'''

FAKE_CODEX = r'''
import json, sys, threading
interrupted = threading.Event()
def send(m): sys.stdout.write(json.dumps(m) + "\n"); sys.stdout.flush()
def note(method, params): send({"jsonrpc": "2.0", "method": method, "params": params})
n = 0
for line in sys.stdin:
    m = json.loads(line)
    method, rid, p = m.get("method"), m.get("id"), m.get("params") or {}
    if method == "initialize":
        send({"jsonrpc": "2.0", "id": rid, "result": {"userAgent": "fake"}})
    elif method in ("thread/start", "thread/resume"):
        send({"jsonrpc": "2.0", "id": rid, "result": {"thread": {"id": p.get("threadId", "thread-1")}}})
    elif method == "turn/interrupt":
        interrupted.set()
        send({"jsonrpc": "2.0", "id": rid, "result": {}})
    elif method == "turn/start":
        n += 1
        turn, text = f"turn-{n}", p["input"][0]["text"]
        send({"jsonrpc": "2.0", "id": rid, "result": {"turn": {"id": turn, "status": "inProgress", "items": []}}})
        def run(turn=turn, text=text):
            base = {"threadId": "thread-1", "turnId": turn}
            note("item/started", dict(base, item={"type": "commandExecution", "id": "c1", "command": "ls"}))
            note("item/completed", dict(base, item={"type": "commandExecution", "id": "c1", "command": "ls", "aggregatedOutput": "a b", "exitCode": 0}))
            if "slow" in text:
                interrupted.wait(20)
                note("turn/completed", {"threadId": "thread-1", "turn": {"id": turn, "status": "interrupted", "items": []}})
                return
            note("item/agentMessage/delta", dict(base, itemId="m1", delta="codex says: "))
            note("item/agentMessage/delta", dict(base, itemId="m1", delta=text))
            note("turn/completed", {"threadId": "thread-1", "turn": {"id": turn, "status": "completed", "items": []}})
        threading.Thread(target=run).start()
'''

FAKE_CLAUDE = r'''
import json, sys, threading, os
interrupted = threading.Event()
resumed = "--resume" in sys.argv
def send(m): sys.stdout.write(json.dumps(m) + "\n"); sys.stdout.flush()
for line in sys.stdin:
    m = json.loads(line)
    if m.get("type") == "control_request" and m["request"]["subtype"] == "interrupt":
        interrupted.set()
        continue
    if m.get("type") != "user":
        continue
    text = m["message"]["content"][0]["text"]
    send({"type": "system", "subtype": "init", "session_id": "claude-session-1"})
    def run(text=text):
        send({"type": "assistant", "message": {"content": [{"type": "tool_use", "id": "tu1", "name": "Bash", "input": {"command": "ls"}}]}})
        send({"type": "user", "message": {"content": [{"type": "tool_result", "tool_use_id": "tu1", "content": "a b"}]}})
        if "slow" in text:
            interrupted.wait(20)
            send({"type": "result", "subtype": "error_during_execution", "is_error": True, "result": "interrupted"})
            return
        for chunk in ("claude says: ", text + (" (resumed)" if resumed else "")):
            send({"type": "stream_event", "event": {"type": "content_block_delta", "delta": {"type": "text_delta", "text": chunk}}})
        send({"type": "result", "subtype": "success", "is_error": False, "result": "ignored when streamed"})
    threading.Thread(target=run).start()
'''

FAKE_TRUEFORGE = r'''
import json, sys, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
port = int(sys.argv[sys.argv.index("--port") + 1])
sessions, cancelled = {}, threading.Event()
class H(BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def reply(self, code, doc):
        body = json.dumps({"data": doc}).encode()
        self.send_response(code); self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
    def do_GET(self):
        if self.path == "/healthz": return self.reply(200, {"status": "ok"})
        sid = self.path.rsplit("/", 1)[-1]
        return self.reply(200, {"id": sid}) if sid in sessions else self.reply(404, {})
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}")
        if self.path.startswith("/api/v1/settings/"): return self.reply(201, body.get("manifest"))
        if self.path == "/api/v1/sessions":
            sid = f"s{len(sessions) + 1}"; sessions[sid] = body; return self.reply(201, {"id": sid})
        if self.path.endswith("/cancel"):
            cancelled.set(); return self.reply(200, {})
        if self.path.endswith("/turns"):
            first = body["input"][0]
            self.send_response(200); self.send_header("Content-Type", "text/event-stream"); self.end_headers()
            def ev(e): self.wfile.write(b"data: " + json.dumps(e).encode() + b"\n\n"); self.wfile.flush()
            ev({"type": "turn.created", "id": "t1"})
            if first["type"] == "user.tool_approval":
                ok = first["approval"]["status"] == "allow" and first["tool_call_id"] == "c9" and first["thread_id"] == "th"
                ev({"type": "model.message.delta", "content": "deployed" if ok else "not deployed: " + first["approval"].get("reason", "")})
                ev({"type": "turn.done", "state": {"status": "done", "required_actions": []}}); return
            text = first["content"]
            if "needs approval" in text:
                ev({"type": "model.message", "tool_calls": [{"id": "c9", "function": {"name": "deploy", "arguments": "{\"env\":\"prod\"}"}}]})
                ev({"type": "tool.approval_required", "id": "e1", "thread_id": "th", "tool_calls": [{"id": "c9", "source_event_id": "e0"}]})
                ev({"type": "turn.done", "state": {"status": "done", "output": None, "required_actions": [
                    {"type": "tool.approval_required", "id": "e1", "thread_id": "th", "tool_calls": [{"id": "c9", "source_event_id": "e0"}]}]}}); return
            ev({"type": "model.message", "tool_calls": [{"id": "c1", "function": {"name": "echo", "arguments": "{}"}}]})
            ev({"type": "tool.response", "tool_call_id": "c1", "content": "tool says hi"})
            if "slow" in text:
                cancelled.wait(20); ev({"type": "turn.done", "state": {"status": "cancelled"}}); return
            ev({"type": "model.message.delta", "content": "trueforge says: "})
            ev({"type": "model.message.delta", "content": text})
            ev({"type": "turn.done", "state": {"status": "done", "output": {"content": "ignored when streamed"}}})
ThreadingHTTPServer(("127.0.0.1", port), H).serve_forever()
'''


FAKE_PI = r'''
import json, os, sys, threading
args = sys.argv[1:]
session = args[args.index("--session-id") + 1]
session_dir = args[args.index("--session-dir") + 1]
resumed = os.path.exists(os.path.join(session_dir, session))
os.makedirs(session_dir, exist_ok=True)
open(os.path.join(session_dir, session), "w").close()
aborted = threading.Event()
lock = threading.Lock()
def send(m):
    with lock:
        sys.stdout.write(json.dumps(m) + "\n"); sys.stdout.flush()
def run(rid, text):
    send({"id": rid, "type": "response", "command": "prompt", "success": True, "data": {"disposition": "started"}})
    send({"type": "agent_start"})
    send({"type": "message_update", "assistantMessageEvent": {"type": "thinking_delta", "delta": "thinking"}})
    send({"type": "tool_execution_start", "toolCallId": "t1", "toolName": "read", "args": {"path": "x"}})
    send({"type": "tool_execution_end", "toolCallId": "t1", "toolName": "read", "result": {"content": [{"type": "text", "text": "file body"}]}, "isError": False})
    if "slow" in text:
        aborted.wait(20)
        send({"type": "agent_settled", "aborted": True})
        return
    reply = "pi says: " + text + (" (resumed)" if resumed else "")
    send({"type": "message_update", "assistantMessageEvent": {"type": "text_delta", "delta": reply}})
    send({"type": "agent_settled", "aborted": False})
for line in sys.stdin.buffer:
    m = json.loads(line)
    if m.get("type") == "prompt":
        aborted.clear()
        threading.Thread(target=run, args=(m.get("id"), m["message"])).start()
    elif m.get("type") == "abort":
        aborted.set()
        send({"type": "response", "command": "abort", "success": True})
'''


def install_fakes(bindir: pathlib.Path) -> None:
    for name, src in (("fake-acp", FAKE_ACP), ("codex", FAKE_CODEX), ("claude", FAKE_CLAUDE), ("trueforge", FAKE_TRUEFORGE),
                      ("pi", FAKE_PI)):
        path = bindir / name
        path.write_text(f"#!{sys.executable}\n" + textwrap.dedent(src))
        path.chmod(path.stat().st_mode | stat.S_IEXEC)


class FamilyTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        root = pathlib.Path(cls.tmp.name)
        (root / "bin").mkdir()
        (root / "workspace").mkdir()
        install_fakes(root / "bin")
        os.environ["PATH"] = f"{root / 'bin'}{os.pathsep}{os.environ['PATH']}"
        os.environ["AGENTIDP_WORKSPACE"] = str(root / "workspace")
        os.environ["ACP_COMMAND"] = "fake-acp"
        os.environ["AGENTIDP_MODEL_BASE_URL"] = "http://127.0.0.1:9/v1"
        # A free port, never a fixed one: a fake left running by an earlier run would answer this
        # one's turns, its state not this run's.
        with socket.socket() as free:
            free.bind(("127.0.0.1", 0))
            os.environ["TRUEFORGE_PORT"] = str(free.getsockname()[1])
        for mod in ("arc_acp", "arc_codex", "arc_claude", "arc_trueforge", "arc_pi"):
            sys.modules.pop(mod, None)
        import arc_acp, arc_claude, arc_codex, arc_pi, arc_trueforge  # noqa: E401 - read AGENTIDP_WORKSPACE at import
        cls.adapters = {"acp": arc_acp.AcpAdapter, "codex": arc_codex.CodexAdapter, "claude": arc_claude.ClaudeCodeAdapter,
                        "trueforge": arc_trueforge.TrueForgeAdapter, "pi": arc_pi.PiAdapter}

    @classmethod
    def tearDownClass(cls):
        cls.tmp.cleanup()

    def run_turn(self, adapter, prompt, context="ctx", session="s1"):
        task = arc_shim.Task(f"t-{time.monotonic_ns()}", context, session, prompt, "m")
        histories = arc_shim._Histories()
        arc_shim._run_task(adapter, histories, task, lambda _m: None)
        return task

    def check_turn(self, kind, want_text):
        adapter = self.adapters[kind](arc_shim.Runtime.from_env(""))
        task = self.run_turn(adapter, "hello")
        snap = task.snapshot()
        self.assertEqual(snap["state"], "completed", snap["error"])
        self.assertEqual(snap["output"], want_text)
        kinds = [e["kind"] for e in snap["events"]]
        self.assertIn("tool-use", kinds)
        self.assertIn("tool-result", kinds)
        self.assertEqual(kinds[-1], "text")
        return adapter

    def check_cancel(self, adapter):
        task = arc_shim.Task(f"t-{time.monotonic_ns()}", "ctx", "s1", "go slow", "m")
        worker = threading.Thread(target=arc_shim._run_task, args=(adapter, arc_shim._Histories(), task, lambda _m: None))
        worker.start()
        deadline = time.monotonic() + 10
        while not any(e["kind"] == "tool-result" for e in task.snapshot()["events"]):
            self.assertLess(time.monotonic(), deadline, "the slow turn never started")
            time.sleep(0.05)
        self.assertTrue(task.cancel())
        worker.join(15)
        self.assertFalse(worker.is_alive(), "the turn did not end after its cancel reached the CLI")
        self.assertEqual(task.snapshot()["state"], "canceled")
        # The CLI stays up: the next turn runs on the same process.
        again = self.run_turn(adapter, "after cancel")
        self.assertEqual(again.snapshot()["state"], "completed", again.snapshot()["error"])

    def test_acp(self):
        adapter = self.check_turn("acp", "acp says: hello")
        thinking = [e for e in self.run_turn(adapter, "x").snapshot()["events"] if e["kind"] == "thinking"]
        self.assertEqual(thinking[0]["text"], "thinking")
        self.check_cancel(adapter)

    def test_acp_configured(self):
        """A CLI that reads its endpoint from a config file, speaks the Anthropic API and needs a
        server beside it: the config is rendered into a HOME of the conversation's own, the base
        URL loses /v1, and the agent starts once the prestart server listens."""
        root = pathlib.Path(self.tmp.name)
        template = root / "config.tmpl"
        template.write_text('{"url": "{base_url}", "model": "{model}", "mcp": "{mcp_url}", "gateway": "http://127.0.0.1:{port}"}')
        env = {"ACP_PROTOCOL": "anthropic", "ACP_CONFIG_TEMPLATE": str(template), "ACP_CONFIG_PATH": "~/.fake/config.json",
               "ACP_PRESTART": f"{sys.executable} -m http.server {{port}} --bind 127.0.0.1", "ACP_COMMAND": "fake-acp --gateway {port}",
               "ACP_PRESTART_READY": "http://127.0.0.1:{port}/"}
        old = {k: os.environ.get(k) for k in env}
        os.environ.update(env)
        try:
            adapter = self.adapters["acp"](arc_shim.Runtime.from_env(""))
            task = self.run_turn(adapter, "what were you started with?", context="configured")
            snap = task.snapshot()
            self.assertEqual(snap["state"], "completed", snap["error"])
            import json
            seen = json.loads(snap["output"])
            self.assertTrue(seen["home"].startswith(os.path.join(os.environ["AGENTIDP_WORKSPACE"], "configured", ".arc", "home-")),
                            "the agent's HOME is the conversation's own")
            self.assertEqual(seen["anthropic"], seen["config"]["url"])
            self.assertFalse(seen["config"]["url"].endswith("/v1"), "an Anthropic-API CLI adds /v1 itself")
            self.assertEqual(seen["config"]["mcp"], "", "no tools are bound")
            port = seen["config"]["gateway"].rsplit(":", 1)[1]
            self.assertEqual(seen["argv"], ["--gateway", port], "the command and the prestart server share {port}")
            conv = adapter._conversations.get("configured", "s1")
            self.assertTrue(conv.alive)
            prestart = conv.prestart
            conv.close()
            prestart.wait(10)
            self.assertIsNotNone(prestart.poll(), "the prestart server stops with the agent")
        finally:
            for k, v in old.items():
                if v is None:
                    os.environ.pop(k, None)
                else:
                    os.environ[k] = v

    def test_acp_prestart_started_again_after_an_exit(self):
        """A prestart server that exits before it is ready (OpenClaw's Gateway, once, on CI) is
        started again, and the conversation goes on."""
        root = pathlib.Path(self.tmp.name)
        flaky = root / "bin" / "flaky-server"
        marker = root / "flaky-started-once"
        flaky.write_text(f"#!{sys.executable}\nimport os, sys\n"
                         f"if not os.path.exists({str(marker)!r}):\n    open({str(marker)!r}, 'w').close(); print('first start: exiting'); sys.exit(1)\n"
                         f"os.execv({sys.executable!r}, [{sys.executable!r}, '-m', 'http.server', sys.argv[1], '--bind', '127.0.0.1'])\n")
        flaky.chmod(0o755)
        env = {"ACP_PRESTART": "flaky-server {port}", "ACP_COMMAND": "fake-acp"}
        old = {k: os.environ.get(k) for k in env}
        os.environ.update(env)
        try:
            adapter = self.adapters["acp"](arc_shim.Runtime.from_env(""))
            snap = self.run_turn(adapter, "hello", context="flaky").snapshot()
            self.assertEqual(snap["state"], "completed", snap["error"])
            self.assertTrue(marker.exists(), "the first start exited, and the second served")
        finally:
            for conv, _ in adapter._conversations._items.values():
                conv.close()  # its prestart server runs in a session of its own: it outlives the test
            for k, v in old.items():
                if v is None:
                    os.environ.pop(k, None)
                else:
                    os.environ[k] = v

    def test_acp_prestart_state_moved_aside_when_it_will_not_start(self):
        """A prestart server that will not start on its state (exits, every attempt) has the state
        moved aside, not deleted, starts on fresh state, and the conversation goes on: the agent's
        next prompt carries the conversation so far."""
        root = pathlib.Path(self.tmp.name)
        server = root / "bin" / "stateful-server"
        server.write_text(f"#!{sys.executable}\nimport os, sys\n"
                          "if os.path.exists(os.path.expanduser('~/.state/poisoned')):\n    print('cannot start'); sys.exit(1)\n"
                          "if not os.path.exists(os.path.expanduser('~/.state/config.json')):\n    print('no config'); sys.exit(2)\n"
                          f"os.execv({sys.executable!r}, [{sys.executable!r}, '-m', 'http.server', sys.argv[1], '--bind', '127.0.0.1'])\n")
        server.chmod(0o755)
        template = root / "state-config.tmpl"
        template.write_text('{"model": "{model}"}')
        # The config lives in the state, as OpenClaw's does: it is rendered again after the move.
        env = {"ACP_PRESTART": "stateful-server {port}", "ACP_PRESTART_STATE": "~/.state", "ACP_COMMAND": "fake-acp",
               "ACP_CONFIG_TEMPLATE": str(template), "ACP_CONFIG_PATH": "~/.state/config.json"}
        old = {k: os.environ.get(k) for k in env}
        os.environ.update(env)
        try:
            adapter = self.adapters["acp"](arc_shim.Runtime.from_env(""))
            snap = self.run_turn(adapter, "remember the word kiwi", context="stateful").snapshot()
            self.assertEqual(snap["state"], "completed", snap["error"])
            conv = adapter._conversations.get("stateful", "s1")
            home = next(pathlib.Path(os.environ["AGENTIDP_WORKSPACE"], "stateful", ".arc").glob("home-*"))
            (home / ".state" / "poisoned").write_text("")
            conv.close()
            # A new process (a restart): the server will not start on the poisoned state.
            adapter = self.adapters["acp"](arc_shim.Runtime.from_env(""))
            snap = self.run_turn(adapter, "what was the word?", context="stateful").snapshot()
            self.assertEqual(snap["state"], "completed", snap["error"])
            self.assertIn("remember the word kiwi", snap["output"], "the prompt after the reset carries the conversation")
            aside = list(home.glob(".state.unstartable-*"))
            self.assertEqual(len(aside), 1, "the state is moved aside, once")
            self.assertTrue((aside[0] / "poisoned").exists(), "nothing is deleted")
            snap = self.run_turn(adapter, "and now?", context="stateful").snapshot()
            self.assertNotIn("remember the word kiwi", snap["output"], "only the first prompt after the reset is prefaced")
        finally:
            for conv, _ in adapter._conversations._items.values():
                conv.close()  # its prestart server runs in a session of its own: it outlives the test
            for k, v in old.items():
                if v is None:
                    os.environ.pop(k, None)
                else:
                    os.environ[k] = v

    def test_acp_refuses_bad_config(self):
        for env, want in (({"ACP_PROTOCOL": "grpc"}, "ACP_PROTOCOL"), ({"ACP_MCP": "both"}, "ACP_MCP"),
                          ({"ACP_COMMAND": ""}, "ACP_COMMAND"),
                          ({"ACP_CONFIG_TEMPLATE": "/dev/null", "ACP_CONFIG_PATH": "/etc/x"}, "ACP_CONFIG_PATH")):
            old = {k: os.environ.get(k) for k in env}
            os.environ.update(env)
            try:
                adapter = self.adapters["acp"](arc_shim.Runtime.from_env(""))
                snap = self.run_turn(adapter, "hello", context="refused").snapshot()
                self.assertEqual(snap["state"], "failed", env)
                self.assertIn(want, snap["error"], env)
            finally:
                for k, v in old.items():
                    if v is None:
                        os.environ.pop(k, None)
                    else:
                        os.environ[k] = v

    def test_codex(self):
        adapter = self.check_turn("codex", "codex says: hello")
        self.check_cancel(adapter)
        saved = list(pathlib.Path(os.environ["AGENTIDP_WORKSPACE"], "ctx", ".arc").glob("codex-thread-*"))
        self.assertEqual([p.read_text() for p in saved], ["thread-1"], "the thread is remembered for a resume")

    def test_claude(self):
        adapter = self.check_turn("claude", "claude says: hello")
        self.check_cancel(adapter)
        fresh = self.adapters["claude"](arc_shim.Runtime.from_env(""))
        resumed = self.run_turn(fresh, "again")
        self.assertEqual(resumed.snapshot()["output"], "claude says: again (resumed)",
                         "a new process resumes the conversation's saved session")

    def test_pi(self):
        adapter = self.check_turn("pi", "pi says: hello")
        self.check_cancel(adapter)
        fresh = self.adapters["pi"](arc_shim.Runtime.from_env(""))
        resumed = self.run_turn(fresh, "again")
        self.assertEqual(resumed.snapshot()["output"], "pi says: again (resumed)",
                         "a new process resumes the conversation's session, by the same session id")

    def test_trueforge(self):
        adapter = self.check_turn("trueforge", "trueforge says: hello")
        self.check_cancel(adapter)
        again = self.adapters["trueforge"](arc_shim.Runtime.from_env(""))
        registered, create = [], again._create
        again._create = lambda kind, manifest: (registered.append(kind), create(kind, manifest))[1]
        self.assertEqual(again._session("ctx", "s1"), adapter._session("ctx", "s1"),
                         "a new adapter resumes the conversation's saved TrueForge session")
        self.assertIn("model-providers", registered,
                      "a restarted process registers its model provider again, not trusting the old database's")
        for verdict, want in (("approve", "deployed"), ("deny", "not deployed: too risky")):
            task = arc_shim.Task(f"t-{time.monotonic_ns()}", "ctx", "s1", "this needs approval", "m")
            worker = threading.Thread(target=arc_shim._run_task, args=(adapter, arc_shim._Histories(), task, lambda _m: None))
            worker.start()
            deadline = time.monotonic() + 10
            while task.snapshot()["state"] != "input-required":
                self.assertLess(time.monotonic(), deadline, f"the turn never asked: {task.snapshot()}")
                time.sleep(0.05)
            asking = task.snapshot()["asking"]
            self.assertEqual(asking["toolCalls"][0]["tool"], "deploy", "the caller is asked about the tool call TrueForge wants")
            self.assertTrue(task.answer([{"kind": "data", "data": {"agentidp.input": {"verdict": verdict, "reason": "too risky"}}}]))
            worker.join(15)
            snap = task.snapshot()
            self.assertEqual(snap["state"], "completed", snap["error"])
            self.assertEqual(snap["output"], want)
        adapter.server.proc.terminate()


if __name__ == "__main__":
    unittest.main()
