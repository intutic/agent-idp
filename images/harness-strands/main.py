#!/usr/bin/env python3
"""harness-strands: the Strands Agents catalog harness on arc-shim.

Each turn runs a Strands Agent over the contextId's history (as Strands messages) and the prompt.
Its model is the platform's: Strands' OpenAI provider with its client pointed at
AGENTIDP_MODEL_BASE_URL (the turn's session header on every call), never Strands' default
Bedrock provider. The agent's bound tools (arc_shim.turn_tools, each call a step of the turn) are
Python tools declared with their own JSON schema. Cancelling the task sets the agent's cancel
signal, which stops the turn.
"""

import threading

import arc_shim
from strands import Agent
from strands.models.openai import OpenAIModel
from strands.tools import PythonAgentTool

SYSTEM_MESSAGE = "You are a helpful assistant built with Strands Agents. Answer concisely."


def _tool(bound: arc_shim.BoundTool) -> PythonAgentTool:
    def call(tool_use, **_state):
        try:
            text, status = bound.call(tool_use.get("input") or {}), "success"
        except Exception as e:  # noqa: BLE001 - the model sees the tool's failure, as a tool result
            text, status = str(e), "error"
        return {"toolUseId": tool_use["toolUseId"], "status": status, "content": [{"text": text}]}

    spec = {"name": bound.name, "description": bound.description or bound.name,
            "inputSchema": {"json": bound.parameters or {"type": "object", "properties": {}}}}
    return PythonAgentTool(bound.name, spec, call)


class StrandsAdapter(arc_shim.Adapter):
    name = "harness-strands"
    description = "Strands Agents agent over an OpenAI-compatible chat model, multi-turn per contextId."
    version = "0.1.0"
    skills = [{"id": "chat", "name": "chat", "description": "Tool-calling chat agent", "tags": ["chat", "strands"]}]

    def reply(self, prompt, history, session_id, context_id):
        model = OpenAIModel(client_args={"base_url": self.rt.model_base_url, "api_key": self.rt.api_key,
                                         "default_headers": self.rt.model_headers(session_id) or None,
                                         "timeout": arc_shim.model_timeout()},
                            model_id=self.rt.model_name)
        messages = [{"role": "user" if h["role"] == "user" else "assistant", "content": [{"text": h["content"]}]} for h in history]
        agent = Agent(model=model, messages=messages, tools=[_tool(t) for t in arc_shim.turn_tools(self.rt)],
                      system_prompt=self.rt.system_message, callback_handler=None)
        cancel = threading.Event()
        task = arc_shim.current_task()
        remove = task.on_cancel(cancel.set) if task is not None else (lambda: None)
        try:
            result = agent(prompt, cancel_signal=cancel)
        finally:
            remove()
        if cancel.is_set():
            raise arc_shim.Canceled("the turn was cancelled")
        return str(result).strip()


if __name__ == "__main__":
    arc_shim.serve(StrandsAdapter, SYSTEM_MESSAGE)
