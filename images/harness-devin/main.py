#!/usr/bin/env python3
"""harness-devin: a Devin session (Cognition's cloud agent) on arc-shim.

Devin runs the agent's loop on a machine of its own in Cognition's cloud; the harness drives it over
Devin's API (v3, docs.devin.ai/api-reference). It runs on a ManagedAgent whose model is
Vendor-hosted (model.vendor devin): its calls go to api.devin.ai through the agent's egress gateway,
which swaps the sandbox's placeholder key for the agent's Devin key (a service user's), so the
sandbox holds none.

The organization is the key's (GET /v3/self). One Devin session per contextId, its id kept in the
workspace so a restarted sandbox reuses it: a conversation's first turn opens it with the agent's
system message, the conversation so far and the prompt; a later turn sends its prompt to it as a
message (which also resumes a session Devin put to sleep). A turn's answer is the session's Devin
messages after the prompt, until the session waits for the user or has finished. The agent's model
names Devin's mode (devin_mode) when it is one. Devin's API takes no tools from its caller, so the
agent's bound tools are not offered. A session that waits for an action to be approved (Devin's safe
mode) ends the turn with a note naming the session, where it is approved. A cancel terminates the
session, and the conversation's next turn opens a new one. Every call carries the turn's session
header, which the egress gateway meters the vendor's traffic by and keeps from the vendor.
"""

import json
import os
import pathlib
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

import arc_shim

SYSTEM_MESSAGE = "You are Devin, running as an agent on the Agent-IDP platform. Answer concisely."
WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
API = "https://api.devin.ai"
# How often a turn reads the session, and how long it waits for Devin's answer.
POLL_SECONDS = float(os.environ.get("DEVIN_POLL_SECONDS", "5"))
TURN_SECONDS = float(os.environ.get("DEVIN_TURN_SECONDS", "7200"))
MODES = {"normal", "fast", "fusion", "lite", "ultra", "swe-2-medium", "swe-2-high", "swe-2-max"}
# A running session's status_detail once Devin has answered.
ANSWERED = {"waiting_for_user", "finished"}
# A suspended session's status_detail that a message resumes; any other is a stop.
RESUMABLE = {"inactivity", "user_request", None}


class DevinError(RuntimeError):
    pass


def api_base(model_base_url: str) -> str:
    """The API's base URL, from AGENTIDP_MODEL_BASE_URL."""
    return model_base_url.rstrip("/") or API


def devin_id(session_id: str) -> str:
    """The session's id in a path: its id with the devin- prefix."""
    return session_id if session_id.startswith("devin-") else "devin-" + session_id


def first_prompt(prompt: str, system: str, history: list) -> str:
    """A new session's prompt: the system message, the conversation so far, then the prompt."""
    parts = [system] if system else []
    if history:
        lines = [f"{'User' if h.get('role') == 'user' else 'Assistant'}: {h.get('content', '')}" for h in history]
        parts.append("The conversation so far:\n" + "\n".join(lines))
    return "\n\n".join([*parts, prompt])


def session_spec(prompt: str, model: str, context_id: str) -> dict:
    spec = {"prompt": prompt, "title": f"Agent-IDP {context_id}"[:200], "tags": ["agentidp"]}
    if model in MODES:
        spec["devin_mode"] = model
    return spec


class Client:
    """Devin's API over HTTP, the key as a Bearer token."""

    def __init__(self, base: str, key: str, timeout: float):
        self.base, self.key, self.timeout = base, key, timeout

    def call(self, method: str, path: str, headers: dict, body=None, query=None) -> dict:
        url = self.base + path + ("?" + urllib.parse.urlencode(query) if query else "")
        req = urllib.request.Request(url, method=method, data=None if body is None else json.dumps(body).encode(),
                                     headers={"Authorization": f"Bearer {self.key}", "Content-Type": "application/json",
                                              **headers})
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                data = resp.read()
        except urllib.error.HTTPError as e:
            detail = e.read().decode(errors="replace")[:500]
            raise DevinError(f"Devin's API answered {method} {path} with {e.code}: {detail}") from None
        return json.loads(data) if data else {}


class State:
    """The ids the harness keeps in the workspace: the key's organization, and each contextId's
    session."""

    def __init__(self, path: pathlib.Path):
        self.path, self.lock = path, threading.Lock()
        try:
            self.data = json.loads(path.read_text())
        except (OSError, ValueError):
            self.data = {}
        self.data.setdefault("sessions", {})

    def save(self) -> None:
        self.path.parent.mkdir(parents=True, exist_ok=True)
        tmp = self.path.with_suffix(".tmp")
        tmp.write_text(json.dumps(self.data, indent=2))
        tmp.replace(self.path)


class DevinAdapter(arc_shim.Adapter):
    name = "harness-devin"
    description = "A Devin session, its loop and machine Cognition's, one session per contextId."
    version = "0.1.0"
    skills = [{"id": "agent", "name": "agent", "description": "Devin, Cognition's software engineering agent",
               "tags": ["devin", "cognition"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self.client = Client(api_base(rt.model_base_url), rt.api_key, arc_shim.model_timeout())
        self.state = State(WORKSPACE / ".arc" / "devin" / "state.json")
        self._conversation_locks: dict[str, threading.Lock] = {}

    def _org(self, headers: dict) -> str:
        with self.state.lock:
            if org := self.state.data.get("org"):
                return org
        me = self.client.call("GET", "/v3/self", headers)
        org = me.get("org_id") or me.get("devin_sessions_org_id")
        if not org:
            raise DevinError("the agent's Devin key belongs to no organization that runs sessions")
        with self.state.lock:
            self.state.data["org"] = org
            self.state.save()
        return org

    def _forget(self, context_id: str) -> None:
        with self.state.lock:
            if self.state.data["sessions"].pop(context_id, None) is not None:
                self.state.save()

    def _messages(self, base: str, headers: dict) -> list:
        """The session's messages, every page, in order."""
        items, after = [], None
        while True:
            page = self.client.call("GET", base + "/messages", headers, query={"first": 200, **({"after": after} if after else {})})
            items.extend(page.get("items") or [])
            after = page.get("end_cursor")
            if not page.get("has_next_page") or not after:
                return items

    def reply_stream(self, prompt, history, session_id, context_id):
        headers = self.rt.model_headers(session_id)
        with self.state.lock:
            conversation = self._conversation_locks.setdefault(context_id, threading.Lock())
        with conversation:
            org = self._org(headers)
            sessions = f"/v3/organizations/{urllib.parse.quote(org)}/sessions"
            with self.state.lock:
                known = self.state.data["sessions"].get(context_id)
            if known:
                base = f"{sessions}/{devin_id(known)}"
                seen = {m.get("event_id") for m in self._messages(base, headers)}
                self.client.call("POST", base + "/messages", headers, body={"message": prompt})
            else:
                made = self.client.call("POST", sessions, headers,
                                        body=session_spec(first_prompt(prompt, self.rt.system_message, history),
                                                          self.rt.model_name, context_id))
                with self.state.lock:
                    self.state.data["sessions"][context_id] = made["session_id"]
                    self.state.save()
                base, seen = f"{sessions}/{devin_id(made['session_id'])}", set()
            yield from self._turn(base, headers, context_id, seen)

    def _turn(self, base: str, headers: dict, context_id: str, seen: set):
        task = arc_shim.current_task()
        canceled = threading.Event()
        remove = task.on_cancel(canceled.set) if task is not None else (lambda: None)
        try:
            answered, deadline = False, time.monotonic() + TURN_SECONDS
            while True:
                for m in self._messages(base, headers):
                    if m.get("event_id") in seen:
                        continue
                    seen.add(m.get("event_id"))
                    if m.get("source") == "devin" and m.get("message"):
                        answered = True
                        yield arc_shim.TaskEvent("text", m["message"])
                session = self.client.call("GET", base, headers)
                status, detail = session.get("status"), session.get("status_detail")
                if status in ("exit", "error"):
                    self._forget(context_id)
                    raise DevinError(f"the Devin session ended ({status}{', ' + detail if detail else ''})")
                if status == "suspended" and detail not in RESUMABLE:
                    raise DevinError(f"the Devin session is suspended: {detail}")
                if status == "running" and detail == "waiting_for_approval":
                    yield arc_shim.TaskEvent("text", f"Devin waits for an action to be approved: {session.get('url', '')}")
                    return
                if answered and status == "running" and detail in ANSWERED:
                    return
                if time.monotonic() > deadline:
                    raise DevinError(f"Devin did not answer within {TURN_SECONDS:.0f} seconds")
                if canceled.wait(POLL_SECONDS):
                    self.client.call("DELETE", base, headers)
                    self._forget(context_id)
                    raise arc_shim.Canceled("the turn was canceled, and its Devin session terminated")
        finally:
            remove()


if __name__ == "__main__":
    arc_shim.serve(DevinAdapter, SYSTEM_MESSAGE)
