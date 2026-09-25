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
from google.adk.runners import InMemoryRunner
from google.genai import types

SYSTEM_MESSAGE = "You are a helpful assistant built with Google ADK. Answer concisely."
APP, USER = "harness-googleadk", "agentidp"


class GoogleADKAdapter(arc_shim.Adapter):
    name = "harness-googleadk"
    description = "Google ADK LlmAgent over an OpenAI-compatible model, one ADK session per contextId."
    version = "0.1.0"
    skills = [{"id": "chat", "name": "chat", "description": "LlmAgent answer to a prompt", "tags": ["chat", "google-adk"]}]

    def __init__(self, rt):
        super().__init__(rt)
        model = LiteLlm(model=f"openai/{rt.model_name}", api_base=rt.model_base_url, api_key=rt.api_key)
        self.agent = LlmAgent(name="assistant", model=model, instruction=rt.system_message)
        self.runner = InMemoryRunner(agent=self.agent, app_name=APP)
        self.loop = asyncio.new_event_loop()
        threading.Thread(target=self.loop.run_forever, daemon=True).start()

    async def _run(self, prompt, context_id):
        session_id = context_id or arc_shim._new_id()
        session = await self.runner.session_service.get_session(app_name=APP, user_id=USER, session_id=session_id)
        if session is None:
            await self.runner.session_service.create_session(app_name=APP, user_id=USER, session_id=session_id)
        content = types.Content(role="user", parts=[types.Part(text=prompt)])
        text = ""
        async for event in self.runner.run_async(user_id=USER, session_id=session_id, new_message=content):
            if event.is_final_response() and event.content and event.content.parts:
                text = "".join(p.text or "" for p in event.content.parts)
        return text

    def reply(self, prompt, history, session_id, context_id):
        return asyncio.run_coroutine_threadsafe(self._run(prompt, context_id), self.loop).result(timeout=180)


if __name__ == "__main__":
    arc_shim.serve(GoogleADKAdapter, SYSTEM_MESSAGE)
