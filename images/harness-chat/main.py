#!/usr/bin/env python3
"""harness-chat: Agent-IDP's reference multi-turn Python harness, on arc-shim.

It keeps a per-contextId conversation (arc-shim's history) and answers each turn with OpenAI-
compatible chat completions against AGENTIDP_MODEL_BASE_URL — the system prompt plus the
history, with the agent's bound tools offered as functions and called when the model asks
(arc_shim.openai_chat_with_tools) — forwarding the inbound X-AgentIDP-Session header so the
guardian attributes usage to the session (M16/D17). It is not a catalog entry: it is the smallest stateful harness
the contract admits, the one M15 and M25 exercise, and the template every catalog adapter in
images/harness-* follows (subclass arc_shim.Adapter, implement reply).
"""

import arc_shim

SYSTEM_MESSAGE = (
    "You are harness-chat, Agent-IDP's reference multi-turn harness. Answer concisely; when "
    "asked to write code, reply with exactly one fenced code block and a one-line explanation."
)


class ChatAdapter(arc_shim.Adapter):
    name = "harness-chat"
    description = (
        "Agent-IDP reference multi-turn harness: session-aware, built on arc-shim (the Agent "
        "Runtime Contract server every catalog image shares)."
    )
    version = "0.4.0"
    skills = [{"id": "chat", "name": "chat", "description": "Multi-turn chat with a coding-assistant prompt", "tags": ["chat", "code"]}]

    def reply(self, prompt, history, session_id, context_id):
        messages = [{"role": "system", "content": self.rt.system_message}] + history + [{"role": "user", "content": prompt}]
        return arc_shim.openai_chat_with_tools(self.rt, messages, session_id)


if __name__ == "__main__":
    arc_shim.serve(ChatAdapter, SYSTEM_MESSAGE)
