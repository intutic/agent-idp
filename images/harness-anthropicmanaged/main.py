#!/usr/bin/env python3
"""harness-anthropicmanaged: an Anthropic Managed Agents agent on arc-shim.

Anthropic runs the agent's loop and a container of its own for its built-in tools (bash, files,
code); the harness drives it over the Managed Agents API (the anthropic SDK). It runs on a
ManagedAgent whose model is Vendor-hosted (model.vendor anthropic): its calls go to
api.anthropic.com through the agent's egress gateway, which swaps the sandbox's placeholder key for
the agent's Anthropic key, so the sandbox holds none.

One Managed Agents agent per harness (its model, system message and the agent's bound tools as
custom tools), one environment, and one session per contextId, their ids kept in the workspace
so a restarted sandbox reuses them; a change of model, system message or tools updates the agent
(a new version) and the next turn of each conversation opens a new session on it, the
conversation so far given with its first message. A turn is a user.message on the stream: the
agent's messages are its text, its built-in tool calls its steps; a custom tool call runs the
bound tool in the sandbox and answers its result; a call the agent's auto permission policy
pauses on asks the task's caller (input-required) and answers allow or deny. A cancel sends
user.interrupt. Every call of a turn carries its session header, which the egress gateway meters
the vendor's traffic by and keeps from the vendor.
"""

import hashlib
import json
import os
import pathlib
import threading

import arc_shim

SYSTEM_MESSAGE = "You are a helpful assistant running as an Anthropic Managed Agent. Answer concisely."
WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))
# The agent's built-in tools run in Anthropic's container; its web tools stay off (the job is the
# platform's to give it), and auto lets Anthropic's evaluation pause a call it cannot decide.
TOOLSET = {"type": "agent_toolset_20260401", "default_config": {"enabled": True, "permission_policy": {"type": "auto"}},
           "configs": [{"name": "web_fetch", "enabled": False}, {"name": "web_search", "enabled": False}]}
ENVIRONMENT = {"type": "cloud", "networking": {"type": "limited"}}
APPROVE = ("approve", "approved", "allow", "yes")


def api_base(model_base_url: str) -> str:
    """The API's base URL from AGENTIDP_MODEL_BASE_URL, which names its OpenAI-compatible /v1."""
    return model_base_url.removesuffix("/v1") or "https://api.anthropic.com"


def agent_spec(model: str, system: str, tools: list) -> dict:
    """The Managed Agents agent for a model, a system message and the bound tools (custom tools)."""
    custom = [{"type": "custom", "name": t.name, "description": t.description or t.name,
               "input_schema": t.parameters or {"type": "object", "properties": {}}} for t in tools]
    return {"name": "Agent-IDP agent", "model": model, "system": system, "tools": [TOOLSET, *custom]}


def fingerprint(spec: dict) -> str:
    return hashlib.sha256(json.dumps(spec, sort_keys=True).encode()).hexdigest()


def first_message(prompt: str, history: list) -> str:
    """A new session's first message: the conversation so far, then the prompt."""
    if not history:
        return prompt
    lines = [f"{'User' if h.get('role') == 'user' else 'Assistant'}: {h.get('content', '')}" for h in history]
    return "The conversation so far:\n" + "\n".join(lines) + "\n\n" + prompt


def verdict(reply) -> bool:
    """Whether the caller's answer to a paused tool call allows it: an agentidp.input verdict, or
    a text answer, of approve, allow or yes."""
    for part in reply or []:
        data = part.get("data") if isinstance(part, dict) else None
        if isinstance(data, dict):
            given = data.get("agentidp.input") or data
            if "verdict" in given:
                return str(given["verdict"]).lower() in APPROVE
        elif isinstance(part, dict) and part.get("text"):
            return part["text"].strip().lower() in APPROVE
    return False


def texts(content) -> str:
    return "".join(getattr(b, "text", "") or "" for b in content or [] if getattr(b, "type", "") == "text")


class State:
    """The ids the harness keeps in the workspace: its agent (id, version, fingerprint), its
    environment, and each contextId's session (id and the agent version it runs)."""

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


class AnthropicManagedAdapter(arc_shim.Adapter):
    name = "harness-anthropicmanaged"
    description = "An Anthropic Managed Agents agent, its loop and tool container Anthropic's, one session per contextId."
    version = "0.1.0"
    skills = [{"id": "agent", "name": "agent", "description": "Anthropic-hosted agent with a workspace of its own",
               "tags": ["anthropic", "managed-agents"]}]

    def __init__(self, rt):
        super().__init__(rt)
        import anthropic  # here, not at the top: the adapter's tests run without the SDK

        self.client = anthropic.Anthropic(api_key=rt.api_key, base_url=api_base(rt.model_base_url),
                                          timeout=arc_shim.model_timeout())
        self.state = State(WORKSPACE / ".arc" / "anthropic-managed" / "state.json")
        self._conversation_locks: dict[str, threading.Lock] = {}

    def _agent(self, client, tools: list) -> dict:
        """The agent for this turn's tools: created once, updated when its spec changed."""
        spec = agent_spec(self.rt.model_name, self.rt.system_message, tools)
        want = fingerprint(spec)
        with self.state.lock:
            agent = self.state.data.get("agent")
            if agent and agent["fingerprint"] == want:
                return agent
            made = (client.beta.agents.update(agent["id"], version=agent["version"], **spec) if agent
                    else client.beta.agents.create(**spec, metadata={"agentidp": "harness"}))
            agent = {"id": made.id, "version": made.version, "fingerprint": want}
            self.state.data["agent"] = agent
            if not self.state.data.get("environment"):
                self.state.data["environment"] = client.beta.environments.create(
                    name="Agent-IDP agent", config=ENVIRONMENT).id
            self.state.save()
            return agent

    def _session(self, client, context_id: str, agent: dict) -> tuple:
        """The contextId's session on the agent's version, and whether it is new."""
        with self.state.lock:
            known = self.state.data["sessions"].get(context_id)
            if known and known["version"] == agent["version"]:
                return known["id"], False
            made = client.beta.sessions.create(
                agent={"type": "agent", "id": agent["id"], "version": agent["version"]},
                environment_id=self.state.data["environment"], title=f"Agent-IDP {context_id}"[:200])
            self.state.data["sessions"][context_id] = {"id": made.id, "version": agent["version"]}
            self.state.save()
            return made.id, True

    def _forget(self, context_id: str) -> None:
        with self.state.lock:
            if self.state.data["sessions"].pop(context_id, None) is not None:
                self.state.save()

    def reply_stream(self, prompt, history, session_id, context_id):
        tools = arc_shim.turn_tools(self.rt)
        by_name = {t.name: t for t in tools}
        with self.state.lock:
            conversation = self._conversation_locks.setdefault(context_id, threading.Lock())
        client = self.client.with_options(default_headers=self.rt.model_headers(session_id))
        with conversation:
            sid, new = self._session(client, context_id, self._agent(client, tools))
            yield from self._turn(client, sid, context_id, first_message(prompt, history) if new else prompt, by_name)

    @staticmethod
    def _send(client, sid: str, event: dict) -> None:
        client.beta.sessions.events.send(session_id=sid, events=[event])

    def _turn(self, client, sid: str, context_id: str, text: str, tools: dict):
        task = arc_shim.current_task()
        error = ""
        # Stream first: the stream carries only what happens after it opens.
        with client.beta.sessions.events.stream(session_id=sid) as stream:
            self._send(client, sid, {"type": "user.message", "content": [{"type": "text", "text": text}]})
            remove = (task.on_cancel(lambda: self._send(client, sid, {"type": "user.interrupt"})) if task is not None
                      else (lambda: None))
            try:
                for event in stream:
                    kind = event.type
                    if kind == "agent.message":
                        if out := texts(event.content):
                            yield arc_shim.TaskEvent("text", out)
                    elif kind == "agent.custom_tool_use":
                        result, failed = self._call(tools.get(event.name), event)
                        self._send(client, sid, {"type": "user.custom_tool_result", "custom_tool_use_id": event.id,
                                                 "content": [{"type": "text", "text": result}], "is_error": failed})
                    elif kind in ("agent.tool_use", "agent.mcp_tool_use"):
                        yield arc_shim.TaskEvent("tool-use", event.name, {"tool": event.name, "input": event.input})
                        if getattr(event, "evaluated_permission", None) == "ask":
                            self._confirm(client, sid, task, event)
                    elif kind in ("agent.tool_result", "agent.mcp_tool_result"):
                        yield arc_shim.TaskEvent("tool-result", texts(getattr(event, "content", None)))
                    elif kind == "session.error":
                        error = getattr(getattr(event, "error", None), "message", "") or str(getattr(event, "error", "") or "")
                    elif kind == "session.status_terminated":
                        self._forget(context_id)
                        raise RuntimeError(f"the Managed Agents session ended: {error or 'terminated'}")
                    elif kind == "session.status_idle":
                        reason = event.stop_reason.type
                        if reason == "requires_action":
                            continue  # waiting on a tool result or a confirmation this loop sends
                        if reason == "end_turn":
                            break
                        if reason == "refusal" and (details := getattr(event, "stop_details", None)):
                            error = f"{details.category or 'refused'}: {details.explanation or ''}".rstrip(": ")
                        raise RuntimeError(f"the Managed Agents session stopped ({reason}): {error or 'no error given'}")
            finally:
                remove()
        if task is not None and task.cancel_requested:
            raise arc_shim.Canceled("the turn was interrupted")

    @staticmethod
    def _call(tool, event) -> tuple:
        """A custom tool call's result and whether it failed: a tool's error is the agent's to see."""
        if tool is None:
            return f"error: no tool named {event.name}", True
        try:
            return tool.call(dict(event.input or {})), False
        except Exception as e:  # noqa: BLE001 - any tool failure goes back to the agent
            return f"error: {e}", True

    def _confirm(self, client, sid: str, task, event) -> None:
        """Answers a paused built-in or MCP tool call with the task caller's decision; denied when
        no one is there to ask."""
        reply = task.ask({"kind": "permission", "tool": event.name, "input": event.input}) if task is not None else None
        allowed = verdict(reply)
        confirmation = {"type": "user.tool_confirmation", "tool_use_id": event.id, "result": "allow" if allowed else "deny"}
        if not allowed:
            confirmation["deny_message"] = "The platform's approver denied this call." if reply is not None else "No approver answered."
        self._send(client, sid, confirmation)


if __name__ == "__main__":
    arc_shim.serve(AnthropicManagedAdapter, SYSTEM_MESSAGE)
