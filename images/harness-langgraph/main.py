#!/usr/bin/env python3
"""harness-langgraph: the LangGraph catalog harness on arc-shim.

Each turn runs a LangGraph state graph over the system message, the contextId's history and the
prompt, with langchain-openai pointed at AGENTIDP_MODEL_BASE_URL: the model node, then — while
the model asks for tools — a ToolNode running them and back to the model. The agent's bound
tools (arc_shim.bound_tools: MCP servers and UTCP manuals, narrowed to TOOL_<NAME>_TOOLS) are
LangChain StructuredTools whose call goes through the shim's clients, so a tool's token is
presented the one way the contract says.
"""

import openai  # its Timeout: openai 3.x runs on httpx2, not httpx

import arc_shim
from langchain_core.messages import AIMessage, HumanMessage, SystemMessage
from langchain_core.tools import StructuredTool
from langchain_openai import ChatOpenAI
from langgraph.graph import END, START, MessagesState, StateGraph
from langgraph.prebuilt import ToolNode, tools_condition

SYSTEM_MESSAGE = "You are a helpful assistant built with LangGraph. Answer concisely."


class LangGraphAdapter(arc_shim.Adapter):
    name = "harness-langgraph"
    description = "LangGraph agent: a state graph over an OpenAI-compatible chat model, multi-turn per contextId."
    version = "0.2.0"
    skills = [{"id": "chat", "name": "chat", "description": "Graph-driven chat completion", "tags": ["chat", "langgraph"]}]

    def _graph(self, session_id):
        llm = ChatOpenAI(
            model=self.rt.model_name,
            base_url=self.rt.model_base_url,
            api_key=self.rt.api_key,
            default_headers=self.rt.model_headers(session_id) or None,
            # Connect promptly; then wait as long as the model takes: the turn's timeout and
            # its cancel end a turn, not the client (contract 0.3, ARC-16).
            timeout=openai.Timeout(None, connect=10.0),
            max_retries=1,
        )

        tools = [
            StructuredTool.from_function(func=lambda _t=t, **kwargs: _t.call(kwargs), name=t.name,
                                         description=t.description or t.name, args_schema=t.parameters)
            for t in arc_shim.turn_tools(self.rt)
        ]
        model = llm.bind_tools(tools) if tools else llm

        def call_model(state: MessagesState):
            return {"messages": [model.invoke(state["messages"])]}

        graph = StateGraph(MessagesState)
        graph.add_node("agent", call_model)
        graph.add_edge(START, "agent")
        if tools:
            graph.add_node("tools", ToolNode(tools))
            graph.add_conditional_edges("agent", tools_condition)
            graph.add_edge("tools", "agent")
        else:
            graph.add_edge("agent", END)
        return graph.compile()

    def reply(self, prompt, history, session_id, context_id):
        messages = [SystemMessage(content=self.rt.system_message)]
        for turn in history:
            messages.append(HumanMessage(content=turn["content"]) if turn["role"] == "user" else AIMessage(content=turn["content"]))
        messages.append(HumanMessage(content=prompt))
        result = self._graph(session_id).invoke({"messages": messages})
        last = result["messages"][-1]
        return last.content if isinstance(last.content, str) else str(last.content)


if __name__ == "__main__":
    arc_shim.serve(LangGraphAdapter, SYSTEM_MESSAGE)
