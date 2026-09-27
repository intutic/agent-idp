#!/usr/bin/env python3
"""check-crd-kustomization.py — CI guard for config/crd/kustomization.yaml.

`kubebuilder create api` adds each new CRD to the kustomization's resources, but kinds added
without the scaffold never got there: it listed 12 of the 19 CRDs, so `make install`, `make
deploy` and anything built from config/default installed an incomplete API (found 2026-09-27
running the kubebuilder scaffold specs). Every file under config/crd/bases must be listed, and
nothing else.

Exit 0 when they agree; exit 1 naming every mismatch otherwise.
"""
import pathlib
import sys

import yaml

ROOT = pathlib.Path(__file__).resolve().parent.parent
CRD_DIR = ROOT / "config" / "crd"

listed = set(yaml.safe_load((CRD_DIR / "kustomization.yaml").read_text()).get("resources") or [])
present = {f"bases/{f.name}" for f in (CRD_DIR / "bases").glob("*.yaml")}

problems = [f"config/crd/kustomization.yaml does not list {r}" for r in sorted(present - listed)]
problems += [f"config/crd/kustomization.yaml lists {r}, which does not exist" for r in sorted(listed - present)]
for p in problems:
    print(p, file=sys.stderr)
sys.exit(1 if problems else 0)
