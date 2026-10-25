#!/usr/bin/env python3
"""harness-autogen: the AutoGen (autogen-agentchat) catalog harness on arc-shim.

Each turn runs an AssistantAgent over autogen-ext's OpenAIChatCompletionClient pointed at
AGENTIDP_MODEL_BASE_URL; the contextId's history is replayed as the task's prior messages so
the agent answers in context. The inbound session header travels on the model call.
"""

import asyncio

import arc_shim
from autogen_agentchat.agents import AssistantAgent
from autogen_agentchat.messages import TextMessage
from autogen_core.tools import BaseTool
from autogen_ext.models.openai import OpenAIChatCompletionClient

SYSTEM_MESSAGE = "You are a helpful assistant built with AutoGen. Answer concisely."


class ShimTool(BaseTool):
    """A bound tool (arc_shim.bound_tools) as an AutoGen tool: its arguments typed from the
    tool's JSON schema, its call made through the shim's MCP/UTCP clients."""

    def __init__(self, tool):
        super().__init__(arc_shim.pydantic_args_model(tool), str, tool.name, tool.description or tool.name)
        self._tool = tool

    async def run(self, args, cancellation_token):  # noqa: ARG002
        return await asyncio.to_thread(self._tool.call, args.model_dump(exclude_none=True))


class AutoGenAdapter(arc_shim.Adapter):
    name = "harness-autogen"
    description = "AutoGen AssistantAgent over an OpenAI-compatible model, multi-turn per contextId."
    version = "0.2.0"
    skills = [{"id": "chat", "name": "chat", "description": "AssistantAgent answer to a prompt", "tags": ["chat", "autogen"]}]

    async def _run(self, prompt, history, session_id):
        client = OpenAIChatCompletionClient(
            model=self.rt.model_name,
            base_url=self.rt.model_base_url,
            api_key=self.rt.api_key,
            default_headers=self.rt.model_headers(session_id) or None,
            timeout=arc_shim.model_timeout(),
            model_info={"vision": False, "function_calling": True, "json_output": False,
                        "family": "unknown", "structured_output": False, "multiple_system_messages": False},
        )
        tools = [ShimTool(t) for t in arc_shim.bound_tools(self.rt)]
        # reflect_on_tool_use: after a tool call the model answers from its result, rather than
        # the agent returning the raw result as the turn's reply.
        agent = AssistantAgent("assistant", model_client=client, system_message=self.rt.system_message,
                               tools=tools or None, reflect_on_tool_use=bool(tools))
        task = [TextMessage(content=t["content"], source="user" if t["role"] == "user" else "assistant") for t in history]
        task.append(TextMessage(content=prompt, source="user"))
        result = await agent.run(task=task)
        await client.close()
        for msg in reversed(result.messages):
            if getattr(msg, "source", "") == "assistant" and isinstance(getattr(msg, "content", None), str):
                return msg.content
        return ""

    def reply(self, prompt, history, session_id, context_id):
        return asyncio.run(self._run(prompt, history, session_id))


if __name__ == "__main__":
    arc_shim.serve(AutoGenAdapter, SYSTEM_MESSAGE)
