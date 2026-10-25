#!/usr/bin/env python3
"""harness-aider: the Aider catalog harness on arc-shim.

Each turn drives Aider's own Coder (aider.coders.Coder) in-process against a per-contextId
working directory under /workspace, with the model reached as an OpenAI-compatible provider
at AGENTIDP_MODEL_BASE_URL (Aider talks to it through litellm, configured by environment).
Aider keeps the conversation itself, so the shim's history is not replayed; the reply is what
the coder said for the turn. Git is off — the sandbox is a working copy, not a repository.
Every model call carries the inbound X-AgentIDP-Session header (the coder's model extra_params).

Aider has no tool calling of its own, so bound tools get a pre-step: when the agent has any
(arc_shim.bound_tools), the model is first asked the turn's prompt with them offered, through the
shim's tool loop, and what it answered from the tools' results is handed to Aider as context
ahead of the prompt.
"""

import io
import os
import pathlib
import threading
from contextlib import redirect_stdout

import arc_shim

SYSTEM_MESSAGE = "You are Aider, an AI pair programmer. Make requested changes in /workspace and explain briefly."
WORKSPACE = pathlib.Path(os.environ.get("AGENTIDP_WORKSPACE", "/workspace"))


class AiderAdapter(arc_shim.Adapter):
    name = "harness-aider"
    description = "Aider pair-programming agent over an OpenAI-compatible model; one coder per contextId in /workspace."
    version = "0.2.0"
    skills = [{"id": "code", "name": "code", "description": "Edit files in the workspace as asked", "tags": ["code", "aider"]}]

    def __init__(self, rt):
        super().__init__(rt)
        # Aider reads the OpenAI-compatible endpoint from litellm's environment.
        os.environ["OPENAI_API_BASE"] = rt.model_base_url
        os.environ["OPENAI_API_KEY"] = rt.api_key
        os.environ.setdefault("LITELLM_LOCAL_MODEL_COST_MAP", "True")  # no network lookup of pricing tables
        self._coders = {}
        self._lock = threading.Lock()

    def _coder(self, context_id):
        from aider.coders import Coder
        from aider.io import InputOutput
        from aider.models import Model

        key = context_id or "stateless"
        with self._lock:
            coder = self._coders.get(key)
            if coder is not None:
                return coder
            cwd = WORKSPACE / key
            cwd.mkdir(parents=True, exist_ok=True)
            os.chdir(cwd)
            model = Model(f"openai/{self.rt.model_name}")
            io_ = InputOutput(yes=True, pretty=False, fancy_input=False)
            coder = Coder.create(main_model=model, io=io_, fnames=[], use_git=False, auto_commits=False,
                                 stream=False, verbose=False, suggest_shell_commands=False, detect_urls=False)
            if context_id:
                self._coders[key] = coder
            return coder

    def reply(self, prompt, history, session_id, context_id):
        coder = self._coder(context_id)
        headers = self.rt.model_headers(session_id)
        # Aider gives a call ten minutes unless told otherwise (aider.models.request_timeout).
        coder.main_model.extra_params = {"timeout": arc_shim.model_timeout(), **({"extra_headers": headers} if headers else {})}
        message = prompt
        if arc_shim.bound_tools(self.rt):
            gathered = arc_shim.openai_chat_with_tools(self.rt, [
                {"role": "system", "content": "Use the available tools to gather what the request needs, then summarise it."},
                {"role": "user", "content": prompt},
            ], session_id)
            message = f"Context from the agent's tools:\n{gathered}\n\nRequest:\n{prompt}"
        buf = io.StringIO()
        with self._lock, redirect_stdout(buf):
            reply = coder.run(with_message=message)
        text = reply if isinstance(reply, str) and reply.strip() else buf.getvalue().strip()
        return text or "(no reply)"


if __name__ == "__main__":
    arc_shim.serve(AiderAdapter, SYSTEM_MESSAGE)
