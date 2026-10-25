#!/usr/bin/env python3
"""harness-acp-base: an Agent Client Protocol agent as a catalog harness, on arc-shim's ACP family
adapter (arc_acp). The image FROM this one carries the agent; ACP_COMMAND and the other ACP_*
variables (arc_acp's doc) say how to run it."""

import arc_acp
import arc_shim

SYSTEM_MESSAGE = "You are a coding agent running as an Agent-IDP harness. Answer concisely; edit files in the workspace when asked."

if __name__ == "__main__":
    arc_shim.serve(arc_acp.AcpAdapter, SYSTEM_MESSAGE)
