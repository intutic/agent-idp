#!/usr/bin/env python3
"""harness-langchain: the LangChain catalog harness on arc-shim, LangChain v1's create_agent.

Each turn runs an agent made by langchain.agents.create_agent over the contextId's history and
the prompt: the model (langchain-openai pointed at AGENTIDP_MODEL_BASE_URL, the turn's session
header on every call) and, while it asks for them, the agent's bound tools (arc_shim.turn_tools:
MCP servers and UTCP manuals, narrowed to TOOL_<NAME>_TOOLS, each call a step of the turn) as
StructuredTools whose call goes through the shim's clients.
"""

import openai  # its Timeout: openai 3.x runs on httpx2, not httpx

import arc_shim
from langchain.agents import create_agent
from langchain_core.messages import AIMessage, HumanMessage
from langchain_core.tools import StructuredTool
from langchain_openai import ChatOpenAI

SYSTEM_MESSAGE = "You are a helpful assistant built with LangChain. Answer concisely."


class LangChainAdapter(arc_shim.Adapter):
    name = "harness-langchain"
    description = "LangChain v1 agent (create_agent) over an OpenAI-compatible chat model, multi-turn per contextId."
    version = "0.1.0"
    skills = [{"id": "chat", "name": "chat", "description": "Tool-calling chat agent", "tags": ["chat", "langchain"]}]

    def reply(self, prompt, history, session_id, context_id):
        model = ChatOpenAI(
            model=self.rt.model_name, base_url=self.rt.model_base_url, api_key=self.rt.api_key,
            default_headers=self.rt.model_headers(session_id) or None,
            # Connect promptly; then wait as long as the model takes: the turn's timeout and its
            # cancel end a turn, not the client (contract 0.3, ARC-16).
            timeout=openai.Timeout(None, connect=10.0), max_retries=1,
        )
        tools = [StructuredTool.from_function(func=lambda _t=t, **kwargs: _t.call(kwargs), name=t.name,
                                              description=t.description or t.name, args_schema=t.parameters)
                 for t in arc_shim.turn_tools(self.rt)]
        agent = create_agent(model, tools, system_prompt=self.rt.system_message)
        messages = [HumanMessage(content=h["content"]) if h["role"] == "user" else AIMessage(content=h["content"]) for h in history]
        messages.append(HumanMessage(content=prompt))
        last = agent.invoke({"messages": messages})["messages"][-1]
        return last.content if isinstance(last.content, str) else str(last.content)


if __name__ == "__main__":
    arc_shim.serve(LangChainAdapter, SYSTEM_MESSAGE)
