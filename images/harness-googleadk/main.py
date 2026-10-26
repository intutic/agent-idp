#!/usr/bin/env python3
"""harness-googleadk: the Google ADK catalog harness on arc-shim.

Each contextId is an ADK session in the in-memory session service, so the ADK keeps the
conversation itself; each turn runs the LlmAgent through an InMemoryRunner with the model
reached over LiteLLM's OpenAI-compatible provider (ADK's LiteLlm wrapper) at
AGENTIDP_MODEL_BASE_URL.
"""

import asyncio
import threading

import arc_shim
from google.adk.agents import LlmAgent
from google.adk.models.lite_llm import LiteLlm
from google.adk.runners import Runner
from google.adk.sessions import InMemorySessionService
from google.adk.tools import BaseTool
from google.genai import types

SYSTEM_MESSAGE = "You are a helpful assistant built with Google ADK. Answer concisely."
APP, USER = "harness-googleadk", "agentidp"


class ShimTool(BaseTool):
    """A bound tool (arc_shim.bound_tools) as an ADK tool: declared with its JSON schema, called
    through the shim's MCP/UTCP clients."""

    def __init__(self, tool):
        super().__init__(name=tool.name, description=tool.description or tool.name)
        self._tool = tool

    def _get_declaration(self):
        return types.FunctionDeclaration(name=self._tool.name, description=self.description,
                                         parameters_json_schema=self._tool.parameters)

    async def run_async(self, *, args, tool_context):  # noqa: ARG002
        return await asyncio.to_thread(self._tool.call, args)


class GoogleADKAdapter(arc_shim.Adapter):
    name = "harness-googleadk"
    description = "Google ADK LlmAgent over an OpenAI-compatible model, one ADK session per contextId."
    version = "0.2.0"
    skills = [{"id": "chat", "name": "chat", "description": "LlmAgent answer to a prompt", "tags": ["chat", "google-adk"]}]

    def __init__(self, rt):
        super().__init__(rt)
        # One session store for every turn; the agent and its model are built per turn, so the
        # model call carries that turn's X-AgentIDP-Session header.
        self.sessions = InMemorySessionService()
        self.loop = asyncio.new_event_loop()
        threading.Thread(target=self.loop.run_forever, daemon=True).start()

    def _runner(self, session_header, tools):
        model = LiteLlm(model=f"openai/{self.rt.model_name}", api_base=self.rt.model_base_url, api_key=self.rt.api_key,
                        extra_headers=self.rt.model_headers(session_header) or None, timeout=arc_shim.model_timeout())
        agent = LlmAgent(name="assistant", model=model, instruction=self.rt.system_message,
                         tools=[ShimTool(t) for t in tools])
        return Runner(app_name=APP, agent=agent, session_service=self.sessions)

    async def _run(self, prompt, context_id, session_header, tools):
        session_id = context_id or arc_shim._new_id()
        session = await self.sessions.get_session(app_name=APP, user_id=USER, session_id=session_id)
        if session is None:
            await self.sessions.create_session(app_name=APP, user_id=USER, session_id=session_id)
        content = types.Content(role="user", parts=[types.Part(text=prompt)])
        text = ""
        async for event in self._runner(session_header, tools).run_async(user_id=USER, session_id=session_id, new_message=content):
            if event.is_final_response() and event.content and event.content.parts:
                text = "".join(p.text or "" for p in event.content.parts)
        return text

    def reply(self, prompt, history, session_id, context_id):
        # No cap of its own: the turn timeout (AGENTIDP_TURN_TIMEOUT_SECONDS) bounds the turn.
        # The tools are taken here, on the turn's thread, where their calls are the turn's steps.
        tools = arc_shim.turn_tools(self.rt)
        return asyncio.run_coroutine_threadsafe(self._run(prompt, context_id, session_id, tools), self.loop).result()


if __name__ == "__main__":
    arc_shim.serve(GoogleADKAdapter, SYSTEM_MESSAGE)
