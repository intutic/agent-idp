#!/usr/bin/env python3
"""harness-pi: the Pi catalog harness on arc-shim, Pi's RPC family adapter (arc_pi): one
`pi --mode rpc` per conversation, its session resumed from the workspace, the platform's model
and the bound tools in the conversation's own Pi agent directory."""

import arc_pi
import arc_shim

SYSTEM_MESSAGE = "You are Pi, a software engineering agent. Work in the current directory and answer briefly."

if __name__ == "__main__":
    arc_shim.serve(arc_pi.PiAdapter, SYSTEM_MESSAGE)
