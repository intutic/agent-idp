#!/usr/bin/env python3
"""harness-codex: OpenAI's Codex CLI as the Codex catalog harness, on arc-shim's Codex app-server
family adapter (arc_codex): one `codex app-server` per conversation, its thread resumed from the
workspace, each turn's steps streamed to the task, cancel as `turn/interrupt`."""

import arc_codex
import arc_shim

SYSTEM_MESSAGE = "You are Codex running as an Agent-IDP harness. Answer concisely; edit files in the workspace when asked."

if __name__ == "__main__":
    arc_shim.serve(arc_codex.CodexAdapter, SYSTEM_MESSAGE)
