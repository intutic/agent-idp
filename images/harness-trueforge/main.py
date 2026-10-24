#!/usr/bin/env python3
"""harness-trueforge: TrueForge, TrueFoundry's MIT-licensed agent server, as the TrueForge catalog
harness, on arc-shim's TrueForge adapter (arc_trueforge): the server runs in this container on
localhost only, one TrueForge session per conversation, its turns streamed to the task."""

import arc_shim
import arc_trueforge

SYSTEM_MESSAGE = "You are a TrueForge agent running as an Agent-IDP harness. Answer concisely."

if __name__ == "__main__":
    arc_shim.serve(arc_trueforge.TrueForgeAdapter, SYSTEM_MESSAGE)
