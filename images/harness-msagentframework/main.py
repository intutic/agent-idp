#!/usr/bin/env python3
"""harness-msagentframework: the Microsoft Agent Framework catalog harness on arc-shim.

Each turn runs an Agent over the framework's OpenAIChatCompletionClient (the separately
versioned agent-framework-openai provider; the Chat Completions client, not the Responses-API
OpenAIChatClient, so any OpenAI-compatible endpoint serves it) pointed at AGENTIDP_MODEL_BASE_URL, with the system message as
its instructions and the contextId's history replayed as prior messages so the agent answers in
context.
"""

import asyncio

import arc_shim
from agent_framework import Agent, FunctionTool, Message
from agent_framework.openai import OpenAIChatCompletionClient
from openai import AsyncOpenAI

SYSTEM_MESSAGE = "You are a helpful assistant built with Microsoft Agent Framework. Answer concisely."


class MSAgentFrameworkAdapter(arc_shim.Adapter):
    name = "harness-msagentframework"
    description = "Microsoft Agent Framework Agent over an OpenAI-compatible model, multi-turn per contextId."
    version = "0.2.0"
    skills = [{"id": "chat", "name": "chat", "description": "ChatAgent answer to a prompt", "tags": ["chat", "agent-framework"]}]

    async def _run(self, prompt, history, session_id):
        # Its own client: the framework takes no timeout, and openai's default (ten minutes) would
        # end a call the contract lets run.
        openai_client = AsyncOpenAI(api_key=self.rt.api_key, base_url=self.rt.model_base_url,
                                    default_headers=self.rt.model_headers(session_id) or None, timeout=arc_shim.model_timeout())
        client = OpenAIChatCompletionClient(model=self.rt.model_name, async_client=openai_client)
        # The agent's bound tools (arc_shim.bound_tools) as function tools: the JSON schema is the
        # input model, and the call goes through the shim's MCP/UTCP clients.
        tools = [FunctionTool(name=t.name, description=t.description or t.name, input_model=t.parameters,
                              func=lambda _t=t, **kwargs: _t.call(kwargs))
                 for t in arc_shim.bound_tools(self.rt)]
        agent = Agent(client, self.rt.system_message, name="assistant", tools=tools or None)
        messages = [Message(role="user" if t["role"] == "user" else "assistant", contents=[t["content"]]) for t in history]
        messages.append(Message(role="user", contents=[prompt]))
        result = await agent.run(messages)
        return result.text if getattr(result, "text", None) is not None else str(result)

    def reply(self, prompt, history, session_id, context_id):
        return asyncio.run(self._run(prompt, history, session_id))


if __name__ == "__main__":
    arc_shim.serve(MSAgentFrameworkAdapter, SYSTEM_MESSAGE)
