#!/usr/bin/env python3
"""harness-smolagents: the smolagents catalog harness on arc-shim, a ToolCallingAgent.

Each turn runs a ToolCallingAgent on the platform's model (an OpenAIServerModel pointed at
AGENTIDP_MODEL_BASE_URL, the turn's session header on every call). smolagents takes one task text,
so the contextId's history goes before the prompt. The agent's bound tools (arc_shim.turn_tools,
each call a step of the turn) are smolagents Tools: their inputs the JSON schema's properties
(optional ones nullable), their call through the shim's clients.
"""

import arc_shim
from smolagents import OpenAIServerModel, Tool, ToolCallingAgent

SYSTEM_MESSAGE = "You are a helpful assistant built with smolagents. Answer concisely."
MAX_STEPS = 20
_TYPES = {"string", "boolean", "integer", "number", "array", "object", "null"}


def _tool(bound: arc_shim.BoundTool) -> Tool:
    schema = bound.parameters or {}
    required = set(schema.get("required") or [])
    inputs = {}
    for key, prop in (schema.get("properties") or {}).items():
        kind = prop.get("type") if isinstance(prop.get("type"), str) and prop.get("type") in _TYPES else "any"
        inputs[key] = {"type": kind, "description": prop.get("description") or key}
        if key not in required:
            inputs[key]["nullable"] = True

    class Bound(Tool):
        name = bound.name
        description = bound.description or bound.name
        output_type = "string"
        skip_forward_signature_validation = True  # forward takes the schema's arguments as **kwargs

        def forward(self, **kwargs):
            return bound.call({k: v for k, v in kwargs.items() if v is not None})

    Bound.inputs = inputs
    return Bound()


class SmolagentsAdapter(arc_shim.Adapter):
    name = "harness-smolagents"
    description = "smolagents ToolCallingAgent over an OpenAI-compatible chat model, multi-turn per contextId."
    version = "0.1.0"
    skills = [{"id": "chat", "name": "chat", "description": "Tool-calling agent", "tags": ["chat", "smolagents"]}]

    def reply(self, prompt, history, session_id, context_id):
        model = OpenAIServerModel(model_id=self.rt.model_name, api_base=self.rt.model_base_url, api_key=self.rt.api_key,
                                  client_kwargs={"default_headers": self.rt.model_headers(session_id) or None,
                                                 "timeout": arc_shim.model_timeout()})
        agent = ToolCallingAgent(tools=[_tool(t) for t in arc_shim.turn_tools(self.rt)], model=model,
                                 instructions=self.rt.system_message, max_steps=MAX_STEPS, verbosity_level=0)
        return str(agent.run(arc_shim.preface(prompt, arc_shim.history_turns(history))))


if __name__ == "__main__":
    arc_shim.serve(SmolagentsAdapter, SYSTEM_MESSAGE)
