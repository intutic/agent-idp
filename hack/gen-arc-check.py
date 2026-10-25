#!/usr/bin/env python3
"""gen-arc-check.py — flatten the Agent Runtime Contract checker into one standard-library file.

docs/rfcs/followups/arc_check.go.txt is what we send upstream maintainers who ask how the
contract is checked: one `main` package, no imports outside the Go standard library, no link
back to this repository. It used to be a hand-made concatenation, and it drifted (it stopped
at ARC-8 after ARC-9 landed). Now it is generated from pkg/harness/conformance and
cmd/agent-conformance, and `--check` (run by `make verify-generate`) fails when the committed
copy is stale.

    hack/gen-arc-check.py           # rewrite the file
    hack/gen-arc-check.py --check   # exit 1 if it is out of date
"""
import os
import pathlib
import re
import subprocess
import sys
import tempfile

ROOT = pathlib.Path(__file__).resolve().parent.parent
LIB_DIR = ROOT / "pkg" / "harness" / "conformance"
# grpc.go holds ARC-13, the one check that needs packages outside the standard library; the
# flattened checker leaves it out (conformance.go skips ARC-13 when it is absent).
# posture.go holds ARC-19 and ARC-20's in-cluster checks, which need a Kubernetes client: the
# flattened checker leaves it out too, with cmd/agent-conformance/posture.go.
LIB_EXCLUDE = {"grpc.go", "posture.go"}
CLI = ROOT / "cmd" / "agent-conformance" / "main.go"
OUT = ROOT / "docs" / "rfcs" / "followups" / "arc_check.go.txt"
MODULE_PKG = "github.com/intutic/agent-idp/pkg/harness/conformance"

HEADER = """// Agent Runtime Contract conformance checker — single file, standard library only.
//
//	go run arc_check.go -url http://your-agent.example/            # agent served at /
//	go run arc_check.go -url http://gw/a2a/ns/name/ -expect-card-url http://gw/a2a/ns/name/
//
// It prints one line per numbered requirement (ARC-n, MUST or SHOULD) and exits 1 when any
// MUST fails. Generated from the checker our own suite runs; do not edit by hand.
"""

IMPORT_BLOCK = re.compile(r"^import \((.*?)^\)\n", re.S | re.M)


def split(path):
    """Returns (imports, body): the file's import paths and everything after its import block."""
    src = path.read_text()
    m = IMPORT_BLOCK.search(src)
    if not m:
        sys.exit(f"{path}: no import block")
    imports = [line.strip() for line in m.group(1).splitlines() if line.strip()]
    return imports, src[m.end():]


def render():
    lib_imports, lib_body = [], ""
    for path in sorted(LIB_DIR.glob("*.go")):
        if path.name.endswith("_test.go") or path.name in LIB_EXCLUDE:
            continue
        imports, body = split(path)
        lib_imports += imports
        lib_body += body
    cli_imports, cli_body = split(CLI)
    imports = sorted({i for i in lib_imports + cli_imports if i != f'"{MODULE_PKG}"'})
    stray = [i for i in imports if "." in i.strip('"').split("/")[0]]
    if stray:
        sys.exit(f"the checker imports non-standard-library packages {stray}; the flattened file must not")
    cli_body = cli_body.replace("conformance.", "")
    src = HEADER + "package main\n\nimport (\n" + "".join(f"\t{i}\n" for i in imports) + ")\n" + lib_body + cli_body
    return subprocess.run(["gofmt"], input=src, capture_output=True, text=True, check=True).stdout


def compiles(src):
    """Vets the flattened file as a standalone program: it is what upstream maintainers run, and
    it once went months not compiling because nothing tried."""
    with tempfile.TemporaryDirectory() as d:
        main_go = pathlib.Path(d) / "main.go"
        main_go.write_text(src)
        env = dict(os.environ, GO111MODULE="off", GOFLAGS="")
        out = subprocess.run(["go", "vet", str(main_go)], cwd=d, capture_output=True, text=True, env=env)
        if out.returncode != 0:
            sys.exit(f"the flattened checker does not compile:\n{out.stderr}")


def main():
    want = render()
    compiles(want)
    if "--check" in sys.argv[1:]:
        if not OUT.exists() or OUT.read_text() != want:
            print(f"{OUT.relative_to(ROOT)} is out of date; run hack/gen-arc-check.py", file=sys.stderr)
            sys.exit(1)
        return
    OUT.write_text(want)


if __name__ == "__main__":
    main()
