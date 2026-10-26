#!/usr/bin/env python3
"""harness-openaiagents: the OpenAI Agents SDK catalog harness on arc-shim.

Each turn runs an Agent through the Runner over the contextId's history and the prompt. Its model
is the platform's, as a Chat Completions model on an AsyncOpenAI client pointed at
AGENTIDP_MODEL_BASE_URL (the turn's session header on every call); the agent's bound tools
(arc_shim.turn_tools, each call a step of the turn) are FunctionTools declared with their own JSON
schema. The SDK's trace export (to OpenAI's platform) is off: the sandbox has no route there, and
the platform keeps its own record of the turn.
"""

import asyncio
import json

import arc_shim
from agents import Agent, FunctionTool, OpenAIChatCompletionsModel, RunConfig, Runner, set_tracing_disabled
from openai import AsyncOpenAI

SYSTEM_MESSAGE = "You are a helpful assistant built with the OpenAI Agents SDK. Answer concisely."
MAX_TURNS = 25

set_tracing_disabled(True)


def _function_tool(tool: arc_shim.BoundTool) -> FunctionTool:
    async def invoke(_ctx, args: str):
        return await asyncio.to_thread(tool.call, json.loads(args or "{}"))

    return FunctionTool(name=tool.name, description=tool.description or tool.name, params_json_schema=tool.parameters,
                        on_invoke_tool=invoke, strict_json_schema=False)


class OpenAIAgentsAdapter(arc_shim.Adapter):
    name = "harness-openaiagents"
    description = "OpenAI Agents SDK agent over an OpenAI-compatible chat model, multi-turn per contextId."
    version = "0.1.0"
    skills = [{"id": "chat", "name": "chat", "description": "Tool-calling chat agent", "tags": ["chat", "openai-agents"]}]

    async def _run(self, prompt, history, session_id, tools):
        client = AsyncOpenAI(base_url=self.rt.model_base_url, api_key=self.rt.api_key,
                             default_headers=self.rt.model_headers(session_id) or None, timeout=arc_shim.model_timeout())
        agent = Agent(name="assistant", instructions=self.rt.system_message, tools=tools,
                      model=OpenAIChatCompletionsModel(model=self.rt.model_name, openai_client=client))
        items = [{"role": "user" if h["role"] == "user" else "assistant", "content": h["content"]} for h in history]
        items.append({"role": "user", "content": prompt})
        try:
            result = await Runner.run(agent, items, max_turns=MAX_TURNS, run_config=RunConfig(tracing_disabled=True))
        finally:
            await client.close()
        return str(result.final_output or "")

    def reply(self, prompt, history, session_id, context_id):
        tools = [_function_tool(t) for t in arc_shim.turn_tools(self.rt)]
        return asyncio.run(self._run(prompt, history, session_id, tools))


if __name__ == "__main__":
    arc_shim.serve(OpenAIAgentsAdapter, SYSTEM_MESSAGE)
