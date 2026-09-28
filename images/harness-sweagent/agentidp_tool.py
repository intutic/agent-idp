#!/usr/bin/env python3
"""One bound tool as a SWE-agent command. The harness writes a copy of this script into the
agentidp_tools bundle's bin/ under each tool's command name, next to tools.json, which maps the
command to the tool, its argument types, and the shim's local MCP server. SWE-agent runs
`<command> --<arg> <value> ...` (string values shell-quoted); this rebuilds the typed arguments,
calls the tool, and prints its result as the observation. Standard library only: the sandbox has
no package index."""

import json
import os
import sys
import urllib.request


def arguments(spec, argv):
    if len(argv) % 2:
        sys.exit(f"expected --name value pairs, got {argv!r}")
    raw = {argv[i].removeprefix("--"): argv[i + 1] for i in range(0, len(argv), 2)}
    if spec["json_arguments"]:
        return json.loads(raw.get("arguments") or "{}")
    out = {}
    for name, value in raw.items():
        kind = spec["types"].get(name, "string")
        if kind == "integer":
            out[name] = int(value)
        elif kind == "number":
            out[name] = float(value)
        elif kind == "boolean":
            out[name] = value.lower() == "true"
        elif kind in ("array", "object"):
            out[name] = json.loads(value)  # offered to the model as a JSON-encoded string
        else:
            out[name] = value
    return out


def main():
    here = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    with open(os.path.join(here, "tools.json")) as f:
        bundle = json.load(f)
    spec = bundle["commands"][os.path.basename(sys.argv[0])]
    body = {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
            "params": {"name": spec["tool"], "arguments": arguments(spec, sys.argv[1:])}}
    req = urllib.request.Request(bundle["url"], data=json.dumps(body).encode(),
                                 headers={"Content-Type": "application/json", "Accept": "application/json"})
    with urllib.request.urlopen(req, timeout=120) as resp:
        reply = json.load(resp)
    if "error" in reply:
        sys.exit(reply["error"].get("message", "tool call failed"))
    result = reply["result"]
    print("".join(c.get("text", "") for c in result.get("content", []) if c.get("type") == "text"))
    sys.exit(1 if result.get("isError") else 0)


if __name__ == "__main__":
    main()
