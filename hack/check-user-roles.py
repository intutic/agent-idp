#!/usr/bin/env python3
"""check-user-roles.py — CI guard for the user-facing RBAC.

Every CRD under config/crd/bases must have a viewer, editor and admin ClusterRole in
config/rbac (the kubebuilder scaffold, <singular>_<tier>_role.yaml), listed in
config/rbac/kustomization.yaml, carrying the rbac.agentidp.io/aggregate-to-<tier> label the
aggregate roles (config/rbac/aggregate_roles.yaml: agentidp-viewer/editor/admin) select on,
with the rules the tier means: viewer get/list/watch, editor create/delete/get/list/patch/
update/watch, admin '*', plus get on <plural>/status when the CRD has the subresource.

The chart (charts/agent-idp/templates/operator/user-roles.yaml) must render the same roles
with the same rules and labels, and the same three aggregates — it is a hand-kept mirror
of a hand-kept kinds list, so the drift this catches is real.

Four kinds aggregate their write tiers (editor, admin) elsewhere, per WRITERS: FleetCluster
into agentidp-fleet-admin (placement trusts what a FleetCluster asserts), PlacedAgentReport into
nothing (only each member's reporter add-on writes one), EfficiencyReport into nothing (only the
operator and that add-on write one), PlatformInventory into nothing (only the operator writes it). Their write roles must not carry the
editor or admin label.

Exit 0 when everything agrees; exit 1 naming every mismatch otherwise.
"""
import pathlib
import subprocess
import sys

import yaml

ROOT = pathlib.Path(__file__).resolve().parent.parent
CRD_DIR = ROOT / "config" / "crd" / "bases"
RBAC_DIR = ROOT / "config" / "rbac"
CHART_DIR = ROOT / "charts" / "agent-idp"
GROUP = "platform.agentidp.io"
TIERS = ("viewer", "editor", "admin")
# kind -> the aggregate its write tiers join instead of their own ("" for none).
WRITERS = {"efficiencyreport": "", "fleetcluster": "fleet-admin", "placedagentreport": "", "platforminventory": ""}
AGGREGATES = TIERS + ("fleet-admin",)
VERBS = {
    "viewer": ["get", "list", "watch"],
    "editor": ["create", "delete", "get", "list", "patch", "update", "watch"],
    "admin": ["*"],
}


def crds():
    out = []
    for path in sorted(CRD_DIR.glob("*.yaml")):
        crd = yaml.safe_load(path.read_text())
        names = crd["spec"]["names"]
        status = any("status" in (v.get("subresources") or {}) for v in crd["spec"]["versions"])
        out.append((names["singular"], names["plural"], status))
    return out


def expected_rules(plural, status, tier):
    rules = [{"apiGroups": [GROUP], "resources": [plural], "verbs": VERBS[tier]}]
    if status:
        rules.append({"apiGroups": [GROUP], "resources": [plural + "/status"], "verbs": ["get"]})
    return normalize(rules)


def normalize(rules):
    return sorted(
        tuple(sorted((key, tuple(sorted(value))) for key, value in rule.items()))
        for rule in rules or []
    )


def helm_roles():
    cmd = ["helm", "template", "agentidp", str(CHART_DIR)]
    result = subprocess.run(cmd, capture_output=True, text=True)
    if result.returncode != 0:
        raise SystemExit(f"helm template failed:\n{result.stderr}")
    roles = {}
    for doc in yaml.safe_load_all(result.stdout):
        if doc and doc.get("kind") == "ClusterRole":
            roles[doc["metadata"]["name"]] = doc
    return roles


def main():
    problems = []
    kustomization = yaml.safe_load((RBAC_DIR / "kustomization.yaml").read_text())["resources"]
    chart = helm_roles()
    for singular, plural, status in crds():
        for tier in TIERS:
            name = f"{singular}-{tier}-role"
            aggregate = WRITERS[singular] if tier != "viewer" and singular in WRITERS else tier
            label = f"rbac.agentidp.io/aggregate-to-{aggregate}" if aggregate else None
            forbidden = [f"rbac.agentidp.io/aggregate-to-{t}" for t in AGGREGATES if t != aggregate]
            filename = f"{singular}_{tier}_role.yaml"
            path = RBAC_DIR / filename
            want = expected_rules(plural, status, tier)
            if not path.exists():
                problems.append(f"config/rbac/{filename}: missing (scaffold the {tier} role for {singular})")
            else:
                role = yaml.safe_load(path.read_text())
                if role["metadata"]["name"] != name:
                    problems.append(f"config/rbac/{filename}: name {role['metadata']['name']!r}, want {name!r}")
                labels = role["metadata"].get("labels", {})
                if label and labels.get(label) != "true":
                    problems.append(f"config/rbac/{filename}: missing label {label}=true (not aggregated)")
                problems += [f"config/rbac/{filename}: must not carry {f} (aggregated too widely)" for f in forbidden if f in labels]
                if normalize(role.get("rules")) != want:
                    problems.append(f"config/rbac/{filename}: rules differ from the {tier} tier for {plural}")
                if filename not in kustomization:
                    problems.append(f"config/rbac/kustomization.yaml: {filename} not listed")
            rendered = chart.get(name)
            if rendered is None:
                problems.append(f"chart: ClusterRole {name} not rendered (add {singular} to user-roles.yaml)")
            else:
                labels = rendered["metadata"].get("labels", {})
                if label and labels.get(label) != "true":
                    problems.append(f"chart: ClusterRole {name} missing label {label}=true")
                problems += [f"chart: ClusterRole {name} must not carry {f} (aggregated too widely)" for f in forbidden if f in labels]
                if normalize(rendered.get("rules")) != want:
                    problems.append(f"chart: ClusterRole {name} rules differ from config/rbac/{filename}")
    if "aggregate_roles.yaml" not in kustomization:
        problems.append("config/rbac/kustomization.yaml: aggregate_roles.yaml not listed")
    aggregates = {
        doc["metadata"]["name"]: doc
        for doc in yaml.safe_load_all((RBAC_DIR / "aggregate_roles.yaml").read_text())
        if doc
    }
    for tier in AGGREGATES:
        name = f"agentidp-{tier}"
        selector = [{"matchLabels": {f"rbac.agentidp.io/aggregate-to-{tier}": "true"}}]
        for source, roles in (("config/rbac/aggregate_roles.yaml", aggregates), ("chart", chart)):
            role = roles.get(name)
            if role is None:
                problems.append(f"{source}: aggregate ClusterRole {name} missing")
            elif role.get("aggregationRule", {}).get("clusterRoleSelectors") != selector:
                problems.append(f"{source}: aggregate ClusterRole {name} does not select {selector}")
    if problems:
        print("User RBAC drift:", file=sys.stderr)
        for problem in problems:
            print(f"  - {problem}", file=sys.stderr)
        return 1
    print(f"OK: every CRD has viewer/editor/admin roles in config/rbac and the chart, aggregated into agentidp-{{viewer,editor,admin,fleet-admin}}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
