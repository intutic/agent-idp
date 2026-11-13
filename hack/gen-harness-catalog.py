#!/usr/bin/env python3
"""gen-harness-catalog.py — the harness catalog (hack/harness-catalog.yaml) as everything that lists it.

    hack/gen-harness-catalog.py                  # rewrite the generated files
    hack/gen-harness-catalog.py --check          # exit 1 if one is out of date (verify-generate)
    hack/gen-harness-catalog.py images           # the images to build, in order (bases first)
    hack/gen-harness-catalog.py images --tier T  # the images of the classes in e2e tier T (light, nightly, vendor)
    hack/gen-harness-catalog.py build-args NAME  # an image's --build-arg values, from versions.env
    hack/gen-harness-catalog.py base-args        # every base image as <NAME>_IMAGE=<ref> (TAG from env)
    hack/gen-harness-catalog.py with-bases NAME... # NAME..., each preceded by the base it is FROM
    hack/gen-harness-catalog.py context NAME     # its build context: images (default) or root
    hack/gen-harness-catalog.py checked NAME     # exit 0 when conformance checks the image
    hack/gen-harness-catalog.py class-env NAME   # the env the class running image NAME sets (KEY=VALUE lines)
    hack/gen-harness-catalog.py class-command NAME  # the command the class running image NAME starts (a line per word)
    hack/gen-harness-catalog.py class-bridge NAME   # the bridge image and a2aPort of the class running image NAME, if it has one
    hack/gen-harness-catalog.py class-model-api NAME  # the model API the class running image NAME calls (openai by default; vendor for a vendor-hosted model)
    hack/gen-harness-catalog.py class-tool-gates NAME  # whether that class asks Intutic's tool-call gate before its tool calls (true/false)
    hack/gen-harness-catalog.py class-tool-calling NAME  # whether that class takes bound tools (true/false)
    hack/gen-harness-catalog.py class-intutic-hooks NAME  # Intutic's name for that class's coding CLI, whose hook gate covers its own tools ("" for none)
    hack/gen-harness-catalog.py matrix           # CI's conformance matrix (JSON)

Generated: the harnessClasses block of charts/agent-idp/values.yaml and dev-values.yaml, and
docs/guides/harness-catalog.md. The e2e matrices read the catalog themselves.
"""
from __future__ import annotations

import json
import os
import pathlib
import re
import sys

import yaml

ROOT = pathlib.Path(__file__).resolve().parent.parent
CATALOG = ROOT / "hack" / "harness-catalog.yaml"
VERSIONS = ROOT / "hack" / "versions.env"
VALUES = ROOT / "charts" / "agent-idp" / "values.yaml"
DEV_VALUES = ROOT / "charts" / "agent-idp" / "dev-values.yaml"
GUIDE = ROOT / "docs" / "guides" / "harness-catalog.md"
REGISTRY = "ghcr.io/intutic"
BEGIN = "# BEGIN harness catalog (hack/gen-harness-catalog.py from hack/harness-catalog.yaml: edit the catalog, not this block)"
END = "# END harness catalog"
CAP_ORDER = ["toolCalling", "toolProtocols", "workspace", "kagentBYO", "asyncTasks", "cancel", "inputRequired",
             "eventStream", "a2aVersions", "modelAPI", "toolGates", "intuticHooks"]



# A class's defaults.command when it names none: the Python harnesses' (images/arc-shim).
DEFAULT_COMMAND = ["python3", "/app/main.py"]

def load() -> dict:
    cat = yaml.safe_load(CATALOG.read_text())
    images = {i["name"]: i for i in cat["images"]}
    for c in cat["classes"]:
        if c["image"] not in images:
            sys.exit(f"harness-catalog.yaml: class {c['class']} runs image {c['image']}, which images does not list")
        if c["class"] != c["class"].lower() or c["type"].lower() != c["class"]:
            sys.exit(f"harness-catalog.yaml: class {c['class']} must be its type ({c['type']}) in lower case")
    classes = {c["class"] for c in cat["classes"]}
    for e in cat["intutic"]:
        if e.get("class") and e["class"] not in classes:
            sys.exit(f"harness-catalog.yaml: intutic entry {e['id']} names class {e['class']}, which classes does not list")
    return cat


def versions() -> dict:
    out = {}
    for line in VERSIONS.read_text().splitlines():
        m = re.match(r"^([A-Z0-9_]+)=(.*)$", line.strip())
        if m:
            out[m.group(1)] = m.group(2)
    return out


def plain(s: str) -> str:
    """A block-context scalar: plain unless YAML would read it as something else."""
    if s == "" or ": " in s or " #" in s or s[0] in "'\"-?:,[]{}#&*!|>%@`" or s != s.strip():
        return json.dumps(s)
    return s


def flow(v) -> str:
    """A value in the chart's flow style."""
    if isinstance(v, bool):
        return "true" if v else "false"
    if isinstance(v, list):
        return "[" + ", ".join(flow(x) for x in v) + "]"
    if isinstance(v, dict):
        return "{" + ", ".join(f"{k}: {flow(x)}" for k, x in v.items()) + "}"
    s = str(v)
    if s == "" or re.search(r"(: |#|[{}\[\],&*?|<>=!%@`\"])", s) or s[0] in "'-" or s != s.strip():
        return json.dumps(s)
    return s


def capabilities(cat: dict, c: dict) -> dict:
    caps = dict(cat["capabilityDefaults"])
    caps.update(c.get("capabilities") or {})
    ordered = {k: caps[k] for k in CAP_ORDER if k in caps}
    ordered.update({k: v for k, v in caps.items() if k not in ordered})
    return ordered


def wrap(line: str, width: int = 100) -> list[str]:
    """A flow-style line broken after a comma at width, continued 6 spaces in (the chart's style)."""
    out, cur = [], ""
    for i, part in enumerate(line.split(", ")):
        piece = part if i == 0 else ", " + part
        if cur and len(cur) + len(piece) > width:
            out.append(cur + ",")
            cur = "      " + part
        else:
            cur += piece
    return out + [cur]


def values_block(cat: dict) -> str:
    images = {i["name"]: i for i in cat["images"]}
    lines = [BEGIN, "harnessClasses:"]
    for c in cat["classes"]:
        img = images[c["image"]]
        publishable = img.get("publishable", True)
        for note in (c.get("note") or "").strip().splitlines():
            lines.append(("  # " + note).rstrip())
        lines.append(f"  {c['class']}:")
        if not publishable:
            lines.append("    enabled: false")
        lines.append(f"    description: {plain(c['description'])}")
        repo = f"{REGISTRY}/harness-{img['name']}" if publishable else ""
        tag = "dev" if publishable else ""
        lines.append(f"    image: {{repository: {flow(repo)}, tag: {flow(tag)}}}")
        lines += wrap(f"    capabilities: {flow(capabilities(cat, c))}")
        defaults = {"command": c.get("command", DEFAULT_COMMAND)}
        if c.get("env"):
            defaults["env"] = [{"name": k, "value": str(v)} for k, v in c["env"].items()]
        lines.append(f"    defaults: {flow(defaults)}")
        if c.get("a2aPort"):
            lines.append(f"    a2aPort: {c['a2aPort']}")
        if c.get("bridge"):
            lines.append(f"    bridge: {{image: {{repository: {flow(REGISTRY + '/harness-' + c['bridge'])}, tag: dev}}}}")
    lines.append(END)
    return "\n".join(lines)


def dev_values_block(cat: dict) -> str:
    images = {i["name"]: i for i in cat["images"]}
    local = [c for c in cat["classes"] if not images[c["image"]].get("publishable", True)]
    lines = [BEGIN, "# The harnesses whose images may not be published, built locally",
             "# (hack/build-harness-images.sh <image>): values.yaml leaves them off.", "harnessClasses:"]
    for c in local:
        lines += [f"  {c['class']}:", "    enabled: true",
                  f"    image: {{repository: {REGISTRY}/harness-{c['image']}, tag: dev}}"]
    lines.append(END)
    return "\n".join(lines)


def guide(cat: dict) -> str:
    images = {i["name"]: i for i in cat["images"]}
    by_class = {c["class"]: c for c in cat["classes"]}
    served = {}
    for c in cat["classes"]:
        for i in c.get("intutic") or []:
            served[i] = c["class"]
    out = ["# Harness catalog", "",
           "<!-- Generated by hack/gen-harness-catalog.py from hack/harness-catalog.yaml: edit the catalog, not this file. -->", "",
           "The harness classes the chart installs. A `ManagedAgent` names one with `spec.harness.type` (the Type",
           "column; any case). Every image is built from `images/harness-<image>` with the versions pinned in",
           "`hack/versions.env`, and passes the Agent Runtime Contract checker in CI. An image marked *built locally*",
           "contains software whose licence forbids publishing it, or one outside the CNCF licence allowlist: its class",
           "ships disabled, and you build and push the image yourself",
           "([byo-harness.md](byo-harness.md#claude-code-build-it-yourself) shows how).", "",
           "| Type | Class | Image | What it runs | Workspace | Streams steps |", "|---|---|---|---|---|---|"]
    for c in cat["classes"]:
        img = images[c["image"]]
        caps = capabilities(cat, c)
        image = f"`harness-{img['name']}`" + ("" if img.get("publishable", True) else " (built locally)")
        out.append(f"| `{c['type']}` | `{c['class']}` | {image} | {c['description']} | "
                   f"{'yes' if caps.get('workspace') else ''} | {'yes' if caps.get('eventStream') else ''} |")
    out += ["", "## Intutic's harnesses", "",
            "Every harness and framework [Intutic](https://github.com/intutic/intutic) supports, and the class that runs",
            "it here. A desktop or IDE app runs as its headless sibling. *In progress* marks one whose class is being",
            "built; *waiting on the vendor*, one whose vendor does not yet document what a class needs (its note says what).", "",
            "| Intutic harness | Intutic gate kind | Class here | Note |", "|---|---|---|---|"]
    for e in cat["intutic"]:
        cls = e.get("class") or served.get(e["id"])
        siblings = e.get("siblings") or ([e["sibling"]] if e.get("sibling") else [])
        if cls:
            where = f"`{by_class[cls]['type']}`"
        elif siblings and all(x in by_class for x in siblings):
            where = ", ".join(f"`{by_class[x]['type']}`" for x in siblings) + (" (siblings)" if len(siblings) > 1 else " (sibling)")
        elif e["kind"] == "integration" and e.get("note"):
            where = "—"
        elif e.get("waiting"):
            where = "*waiting on the vendor*"
        else:
            where = "*in progress*"
        out.append(f"| {e['name']} | {e['kind']} | {where} | {e.get('note', '')} |")
    return "\n".join(out) + "\n"


def splice(text: str, block: str, first: str, after: str) -> str:
    """text with its generated block replaced by block: between BEGIN and END once generated, or
    (the first run) from the line starting first up to the text after."""
    if BEGIN in text:
        s, e = text.index(BEGIN), text.index(END) + len(END)
    else:
        s = text.index(first)
        e = text.index(after, s)
    return text[:s] + block + ("" if BEGIN in text else "\n") + text[e:]


def rendered(cat: dict) -> dict[pathlib.Path, str]:
    return {
        VALUES: splice(VALUES.read_text(), values_block(cat), "harnessClasses:\n", "\ntestDoubles:"),
        DEV_VALUES: splice(DEV_VALUES.read_text(), dev_values_block(cat), "# The Claude Code harness, built locally", "\nminio:"),
        GUIDE: guide(cat),
    }


def main(argv: list[str]) -> int:
    cat = load()
    images = cat["images"]
    if argv and argv[0] == "images":
        if argv[1:2] == ["--tier"]:
            print(" ".join(dict.fromkeys(c["image"] for c in cat["classes"] if c["tier"] == argv[2])))
            return 0
        print(" ".join(i["name"] for i in sorted(images, key=lambda i: not i.get("base", False))))
        return 0
    if argv and argv[0] == "build-args":
        img = {i["name"]: i for i in images}.get(argv[1])
        if img is None:
            print(f"unknown harness image: {argv[1]}", file=sys.stderr)
            return 1
        v = versions()
        print(" ".join(f"{p}={v[p]}" for p in img.get("pins", [])))
        return 0
    if argv and argv[0] == "with-bases":
        byname, out = {i["name"]: i for i in images}, []
        for n in argv[1:]:
            if n not in byname:
                print(f"unknown harness image: {n}", file=sys.stderr)
                return 1
            # Its base, the bridge a class running it serves the contract through, then itself.
            bridges = [c["bridge"] for c in cat["classes"] if c["image"] == n and c.get("bridge")]
            for want in (byname[n].get("from"), *bridges, n):
                if want and want not in out:
                    out.append(want)
        print(" ".join(out))
        return 0
    if argv and argv[0] == "context":
        print({i["name"]: i for i in images}[argv[1]].get("context", "images"))
        return 0
    if argv and argv[0] == "checked":
        return 0 if {i["name"]: i for i in images}[argv[1]].get("conformance", True) else 1
    if argv and argv[0] == "base-args":
        tag = os.environ.get("TAG", "dev")
        print(" ".join(f"{i['name'].upper().replace('-', '_')}_IMAGE={REGISTRY}/harness-{i['name']}:{tag}"
                       for i in images if i.get("base")))
        return 0
    if argv and argv[0] == "class-command":
        for c in cat["classes"]:
            if c["image"] == argv[1]:
                print("\n".join(c.get("command", DEFAULT_COMMAND)))
                break
        return 0
    if argv and argv[0] == "class-bridge":
        # The bridge the class running image NAME serves the contract through: "<image> <a2aPort>".
        for c in cat["classes"]:
            if c["image"] == argv[1] and c.get("bridge"):
                print(f"{REGISTRY}/harness-{c['bridge']}:{os.environ.get('TAG', 'dev')} {c['a2aPort']}")
                break
        return 0
    if argv and argv[0] == "class-model-api":
        for c in cat["classes"]:
            if c["image"] == argv[1]:
                caps = capabilities(cat, c)
                print("vendor" if caps.get("vendorModels") else caps.get("modelAPI", "openai"))
                break
        return 0
    if argv and argv[0] == "class-intutic-hooks":
        for c in cat["classes"]:
            if c["image"] == argv[1]:
                print(capabilities(cat, c).get("intuticHooks", ""))
                break
        return 0
    if argv and argv[0] == "class-tool-calling":
        for c in cat["classes"]:
            if c["image"] == argv[1]:
                print("true" if capabilities(cat, c).get("toolCalling") else "false")
                break
        return 0
    if argv and argv[0] == "class-tool-gates":
        for c in cat["classes"]:
            if c["image"] == argv[1]:
                print("true" if capabilities(cat, c).get("toolGates") else "false")
                break
        return 0
    if argv and argv[0] == "class-env":
        for c in cat["classes"]:
            if c["image"] == argv[1]:
                for k, val in (c.get("env") or {}).items():
                    print(f"{k}={val}")
                break
        return 0
    if argv and argv[0] == "matrix":
        print(json.dumps({"harness": [i["name"] for i in images if i.get("conformance", True)]}))
        return 0
    check = bool(argv) and argv[0] == "--check"
    stale = []
    for path, text in rendered(cat).items():
        if path.exists() and path.read_text() == text:
            continue
        if check:
            stale.append(str(path.relative_to(ROOT)))
        else:
            path.write_text(text)
    if stale:
        print("harness catalog: out of date: " + ", ".join(stale) + "; run hack/gen-harness-catalog.py", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
