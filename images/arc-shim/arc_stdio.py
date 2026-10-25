"""arc_stdio: JSON-RPC 2.0 over a child process's stdin/stdout, one message per line, for the
arc-shim family adapters that drive an agent CLI as a long-lived server (Codex's app-server, an
Agent Client Protocol agent). Standard library only, like arc_shim.

    peer = arc_stdio.Peer(["codex", "app-server"], env=..., cwd=...,
                          on_notification=handle, on_request=answer)
    result = peer.call("initialize", {...}, timeout=30)
    peer.notify("initialized", {})

on_notification(method, params) runs on the reader thread, for every notification; on_request
(method, params) answers a request the child sends (an approval, a file read) with its result,
or raises RequestError to answer with an error. A call the child never answers fails when the
child exits, or at its timeout. close() stops the child and everything it started.
"""

from __future__ import annotations

import json
import os
import signal
import subprocess
import threading
from typing import Any, Callable, Optional

import arc_shim


class RequestError(Exception):
    """Raised by an on_request handler to answer the child's request with a JSON-RPC error, or by
    call() when the child answers one."""

    def __init__(self, code: int, message: str, data: Any = None):
        super().__init__(message)
        self.code, self.message, self.data = code, message, data


class Exited(Exception):
    """The child process exited (or was closed) before answering."""


class Peer:
    def __init__(self, args: list[str], env: Optional[dict] = None, cwd=None,
                 on_notification: Optional[Callable[[str, dict], None]] = None,
                 on_request: Optional[Callable[[str, dict], Any]] = None,
                 on_stderr: Optional[Callable[[str], None]] = None):
        self.args = args
        self._on_notification = on_notification or (lambda m, p: None)
        self._on_request = on_request
        self._on_stderr = on_stderr or (lambda line: None)
        # The child outlives the turn that starts it, so it is forked off the shim's lasting thread.
        self._proc = arc_shim.popen_lasting(args, cwd=cwd, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                            stderr=subprocess.PIPE, text=True, bufsize=1, start_new_session=True)
        self._write_lock = threading.Lock()
        self._lock = threading.Lock()
        self._next_id = 0
        self._pending: dict[int, dict] = {}
        self._closed = threading.Event()
        threading.Thread(target=self._read, daemon=True, name=f"stdio-{os.path.basename(args[0])}").start()
        threading.Thread(target=self._read_stderr, daemon=True).start()

    @property
    def alive(self) -> bool:
        return not self._closed.is_set() and self._proc.poll() is None

    def call(self, method: str, params: Optional[dict] = None, timeout: Optional[float] = None) -> Any:
        """Sends a request and waits for its answer: its result, or RequestError for an error."""
        with self._lock:
            self._next_id += 1
            req_id = self._next_id
            slot = {"done": threading.Event(), "result": None, "error": None}
            self._pending[req_id] = slot
        try:
            self._send({"jsonrpc": "2.0", "id": req_id, "method": method, "params": params or {}})
            if not slot["done"].wait(timeout):
                raise TimeoutError(f"{method}: no answer from {self.args[0]} within {timeout}s")
        finally:
            with self._lock:
                self._pending.pop(req_id, None)
        if slot["error"] is not None:
            err = slot["error"]
            if isinstance(err, Exception):
                raise err
            raise RequestError(err.get("code", -32000), err.get("message", "error"), err.get("data"))
        return slot["result"]

    def notify(self, method: str, params: Optional[dict] = None) -> None:
        self._send({"jsonrpc": "2.0", "method": method, "params": params or {}})

    def close(self) -> None:
        """Stops the child: SIGTERM to its process group, SIGKILL after five seconds."""
        if self._closed.is_set():
            return
        self._closed.set()
        try:
            os.killpg(self._proc.pid, signal.SIGTERM)
            self._proc.wait(timeout=5)
        except (ProcessLookupError, PermissionError):
            pass
        except subprocess.TimeoutExpired:
            try:
                os.killpg(self._proc.pid, signal.SIGKILL)
            except (ProcessLookupError, PermissionError):
                pass
        self._fail_pending(Exited(f"{self.args[0]} was closed"))

    def _send(self, msg: dict) -> None:
        line = json.dumps(msg) + "\n"
        with self._write_lock:
            if self._closed.is_set() or self._proc.stdin is None:
                raise Exited(f"{self.args[0]} is not running")
            try:
                self._proc.stdin.write(line)
                self._proc.stdin.flush()
            except (BrokenPipeError, OSError) as e:
                raise Exited(f"{self.args[0]} exited: {e}") from e

    def _read(self) -> None:
        for line in self._proc.stdout:
            line = line.strip()
            if not line:
                continue
            try:
                msg = json.loads(line)
            except ValueError:
                self._on_stderr(f"(stdout, not JSON) {line[:300]}")
                continue
            if not isinstance(msg, dict):
                continue
            if "method" in msg and "id" in msg:
                threading.Thread(target=self._answer, args=(msg,), daemon=True).start()
            elif "method" in msg:
                try:
                    self._on_notification(msg["method"], msg.get("params") or {})
                except Exception as e:  # noqa: BLE001 - a handler's bug must not stop the reader
                    self._on_stderr(f"notification handler failed on {msg['method']}: {e}")
            elif "id" in msg:
                with self._lock:
                    slot = self._pending.get(msg["id"])
                if slot is not None:
                    slot["result"], slot["error"] = msg.get("result"), msg.get("error")
                    slot["done"].set()
        code = self._proc.wait()
        self._closed.set()
        self._fail_pending(Exited(f"{self.args[0]} exited with status {code}"))

    def _answer(self, msg: dict) -> None:
        reply: dict = {"jsonrpc": "2.0", "id": msg["id"]}
        try:
            if self._on_request is None:
                raise RequestError(-32601, f"method not found: {msg['method']}")
            reply["result"] = self._on_request(msg["method"], msg.get("params") or {})
        except RequestError as e:
            reply["error"] = {"code": e.code, "message": e.message}
        except Exception as e:  # noqa: BLE001 - the child gets an error, not silence
            reply["error"] = {"code": -32603, "message": f"{type(e).__name__}: {e}"}
        try:
            self._send(reply)
        except Exited:
            pass

    def _read_stderr(self) -> None:
        for line in self._proc.stderr:
            self._on_stderr(line.rstrip("\n"))

    def _fail_pending(self, err: Exception) -> None:
        with self._lock:
            slots = list(self._pending.values())
        for slot in slots:
            if not slot["done"].is_set():
                slot["error"] = err
                slot["done"].set()
