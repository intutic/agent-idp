#!/usr/bin/env python3
"""harness-openhands: the OpenHands catalog harness on arc-shim.

Each contextId owns one OpenHands SDK Conversation (openhands-sdk, the agent core the OpenHands
application itself runs on) over a per-contextId working directory under /workspace, with the
terminal and file-editor tools. The model is reached through litellm as an OpenAI-compatible
provider at AGENTIDP_MODEL_BASE_URL; the inbound X-AgentIDP-Session header rides along as an
extra header on every model call so the guardian attributes usage to the session. OpenHands
keeps the conversation itself, so the shim's history is not replayed; the reply is the agent's
last message of the turn. Bound tools reach the agent as one MCP server, the shim's localhost
server over every binding (MCP and UTCP, narrowed to TOOL_<NAME>_TOOLS, tokens presented as the
contract says), through the SDK's mcp_config.
"""

import os
import pathlib
import threading

import arc_shim

SYSTEM_MESSAGE = "You are OpenHands, a software engineering agent. Work in /workspace and report what you did briefly."
WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))


class OpenHandsAdapter(arc_shim.Adapter):
    name = "harness-openhands"
    description = "OpenHands SDK agent (terminal + file editor) over an OpenAI-compatible model; one conversation per contextId in /workspace."
    version = "0.2.0"
    skills = [{"id": "code", "name": "code", "description": "Software engineering tasks in the workspace", "tags": ["code", "openhands"]}]

    def __init__(self, rt):
        super().__init__(rt)
        self._conversations = {}
        self._lock = threading.Lock()

    def _conversation(self, context_id, session_id):
        from openhands.sdk import LLM, Agent, Conversation, Tool
        from openhands.tools.file_editor import FileEditorTool
        from openhands.tools.terminal import TerminalTool

        key = context_id or "stateless"
        conv = self._conversations.get(key)
        if conv is not None:
            return conv
        cwd = WORKSPACE / key
        cwd.mkdir(parents=True, exist_ok=True)
        llm = LLM(model=f"openai/{self.rt.model_name}", base_url=self.rt.model_base_url, api_key=self.rt.api_key,
                  extra_headers=self.rt.model_headers(session_id) or None, usage_id=key, native_tool_calling=True,
                  timeout=int(arc_shim.model_timeout()), stream_idle_timeout=int(arc_shim.model_timeout()))
        tools_url = arc_shim.local_mcp_url(self.rt)
        agent = Agent(llm=llm, tools=[Tool(name=TerminalTool.name), Tool(name=FileEditorTool.name)],
                      system_prompt_kwargs={"cli_mode": True},
                      mcp_config={"agentidp": {"url": tools_url, "transport": "http"}} if tools_url else {})
        # Intutic's hook gate, when the policy's tool-call gates cover the CLI's own tools: OpenHands
        # reads hooks.json from the project, which is the user's, so the shim links it into HOME and
        # the conversation is given it.
        hooks = pathlib.Path.home() / ".openhands" / "hooks.json"
        hook_config = None
        if os.environ.get(arc_shim.INTUTIC_HOOKS_HOME_ENV) and hooks.exists():
            from openhands.sdk.hooks import HookConfig
            hook_config = HookConfig.load(path=hooks)
        conv = Conversation(agent=agent, workspace=str(cwd), visualizer=None, max_iteration_per_run=50, hook_config=hook_config)
        if context_id:
            self._conversations[key] = conv
        return conv

    def reply(self, prompt, history, session_id, context_id):
        from openhands.sdk.event import MessageEvent
        from openhands.sdk.llm.message import content_to_str

        with self._lock:
            conv = self._conversation(context_id, session_id)
            before = len(conv.state.events)
            conv.send_message(prompt)
            conv.run()
            events = list(conv.state.events)[before:]
        for ev in reversed(events):
            if isinstance(ev, MessageEvent) and ev.source == "agent":
                text = "\n".join(content_to_str(ev.llm_message.content)).strip()
                if text:
                    return text
        return "(OpenHands finished the turn without a message)"


if __name__ == "__main__":
    arc_shim.serve(OpenHandsAdapter, SYSTEM_MESSAGE)
