#!/usr/bin/env python3
"""harness-ag2: the AG2 catalog harness on arc-shim, AG2 1.x's Agent.

Each turn asks an ag2.Agent on the platform's model (OpenAIConfig pointed at
AGENTIDP_MODEL_BASE_URL, the turn's session header on every call) on the contextId's own stream,
which keeps the conversation's events between its turns (one stream per contextId, in memory, as
an AG2 app keeps them). The agent's bound tools (arc_shim.turn_tools, each call a step of the
turn) are AG2 function tools declared with their own JSON schema.
"""

import asyncio
import threading

import arc_shim
from ag2 import Agent, MemoryStream, tool
from ag2.config import OpenAIConfig
from ag2.utils import CONTEXT_OPTION_NAME

SYSTEM_MESSAGE = "You are a helpful assistant built with AG2. Answer concisely."


def _tool(bound: arc_shim.BoundTool):
    # AG2 hands the tool its own context (CONTEXT_OPTION_NAME) beside the model's arguments.
    return tool(lambda **kwargs: bound.call({k: v for k, v in kwargs.items() if k != CONTEXT_OPTION_NAME}),
                name=bound.name, description=bound.description or bound.name,
                schema=bound.parameters or {"type": "object", "properties": {}})


class AG2Adapter(arc_shim.Adapter):
    name = "harness-ag2"
    description = "AG2 agent over an OpenAI-compatible chat model, one stream per contextId."
    version = "0.1.0"
    skills = [{"id": "chat", "name": "chat", "description": "Tool-calling chat agent", "tags": ["chat", "ag2"]}]

    def __init__(self, rt):
        super().__init__(rt)
        # The streams live on one event loop, which every turn runs on.
        self.streams: dict[str, MemoryStream] = {}
        self.loop = asyncio.new_event_loop()
        threading.Thread(target=self.loop.run_forever, daemon=True, name="ag2-loop").start()

    async def _ask(self, prompt, context_id, session_id, tools):
        config = OpenAIConfig(model=self.rt.model_name, base_url=self.rt.model_base_url, api_key=self.rt.api_key,
                              default_headers=self.rt.model_headers(session_id) or None, timeout=arc_shim.model_timeout())
        agent = Agent("assistant", self.rt.system_message, config=config, tools=tools)
        stream = self.streams.setdefault(context_id, MemoryStream()) if context_id else MemoryStream()
        reply = await agent.ask(prompt, stream=stream)
        return reply.body or ""

    def reply(self, prompt, history, session_id, context_id):
        tools = [_tool(t) for t in arc_shim.turn_tools(self.rt)]
        return asyncio.run_coroutine_threadsafe(self._ask(prompt, context_id, session_id, tools), self.loop).result()


if __name__ == "__main__":
    arc_shim.serve(AG2Adapter, SYSTEM_MESSAGE)
