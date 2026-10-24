#!/usr/bin/env python3
"""harness-claudecode: Anthropic's Claude Code CLI as the ClaudeCode catalog harness, on arc-shim's
Claude Code stream-json family adapter (arc_claude): one long-lived `claude --input-format
stream-json --output-format stream-json` per conversation, its session resumed from the workspace,
each turn's steps streamed to the task, cancel as the CLI's interrupt."""

import arc_claude
import arc_shim

SYSTEM_MESSAGE = "You are Claude Code running as an Agent-IDP harness. Answer concisely; edit files in the workspace when asked."

if __name__ == "__main__":
    arc_shim.serve(arc_claude.ClaudeCodeAdapter, SYSTEM_MESSAGE)
