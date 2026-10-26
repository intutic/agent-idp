#!/usr/bin/env python3
"""harness-pydanticai: the Pydantic AI catalog harness on arc-shim.

Each turn runs an Agent over the contextId's history (as Pydantic AI's message history) and the
prompt. Its model is the platform's, an OpenAI chat model on an AsyncOpenAI client pointed at
AGENTIDP_MODEL_BASE_URL (the turn's session header on every call); the agent's bound tools
(arc_shim.turn_tools, each call a step of the turn) are Tools declared with their own JSON schema.
"""

import arc_shim
from openai import AsyncOpenAI
from pydantic_ai import Agent, Tool
from pydantic_ai.messages import ModelRequest, ModelResponse, TextPart, UserPromptPart
from pydantic_ai.models.openai import OpenAIChatModel
from pydantic_ai.providers.openai import OpenAIProvider

SYSTEM_MESSAGE = "You are a helpful assistant built with Pydantic AI. Answer concisely."


def _tool(tool: arc_shim.BoundTool) -> Tool:
    return Tool.from_schema(lambda **kwargs: tool.call(kwargs), name=tool.name, description=tool.description or tool.name,
                            json_schema=tool.parameters or {"type": "object", "properties": {}})


class PydanticAIAdapter(arc_shim.Adapter):
    name = "harness-pydanticai"
    description = "Pydantic AI agent over an OpenAI-compatible chat model, multi-turn per contextId."
    version = "0.1.0"
    skills = [{"id": "chat", "name": "chat", "description": "Tool-calling chat agent", "tags": ["chat", "pydantic-ai"]}]

    def reply(self, prompt, history, session_id, context_id):
        client = AsyncOpenAI(base_url=self.rt.model_base_url, api_key=self.rt.api_key,
                             default_headers=self.rt.model_headers(session_id) or None, timeout=arc_shim.model_timeout())
        model = OpenAIChatModel(self.rt.model_name, provider=OpenAIProvider(openai_client=client))
        agent = Agent(model, instructions=self.rt.system_message, tools=[_tool(t) for t in arc_shim.turn_tools(self.rt)])
        messages = [ModelRequest(parts=[UserPromptPart(content=h["content"])]) if h["role"] == "user"
                    else ModelResponse(parts=[TextPart(content=h["content"])]) for h in history]
        return str(agent.run_sync(prompt, message_history=messages).output)


if __name__ == "__main__":
    arc_shim.serve(PydanticAIAdapter, SYSTEM_MESSAGE)
