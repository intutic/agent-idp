#!/usr/bin/env python3
"""harness-langgraph: the LangGraph catalog harness on arc-shim.

Each turn runs a one-node LangGraph state graph (MessagesState → chat model → END) over the
system message, the contextId's history and the prompt, with langchain-openai pointed at
AGENTIDP_MODEL_BASE_URL. Bound tools (TOOL_<NAME>_URL) are listed on the card as skills;
LangGraph tool-calling against them is what the MCP tool leg (Slice C follow-up) adds.
"""

import arc_shim
from langchain_core.messages import AIMessage, HumanMessage, SystemMessage
from langchain_openai import ChatOpenAI
from langgraph.graph import END, START, MessagesState, StateGraph

SYSTEM_MESSAGE = "You are a helpful assistant built with LangGraph. Answer concisely."


class LangGraphAdapter(arc_shim.Adapter):
    name = "harness-langgraph"
    description = "LangGraph agent: a state graph over an OpenAI-compatible chat model, multi-turn per contextId."
    version = "0.1.0"
    skills = [{"id": "chat", "name": "chat", "description": "Graph-driven chat completion", "tags": ["chat", "langgraph"]}]

    def _graph(self, session_id):
        llm = ChatOpenAI(
            model=self.rt.model_name,
            base_url=self.rt.model_base_url,
            api_key=self.rt.api_key,
            default_headers=self.rt.model_headers(session_id) or None,
            timeout=120,
            max_retries=1,
        )

        def call_model(state: MessagesState):
            return {"messages": [llm.invoke(state["messages"])]}

        graph = StateGraph(MessagesState)
        graph.add_node("agent", call_model)
        graph.add_edge(START, "agent")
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
