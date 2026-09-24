#!/usr/bin/env python3
"""check-chart-gates.py — M17 CI guard for charts/agent-idp's externalSecrets.enabled
values gate (the master plan's own M17 scope: "chart-template assertions in CI: enabled
renders store + N ExternalSecrets; disabled renders nothing").

Runs `helm template` against the real chart twice — once with externalSecrets.enabled=true
and one providerKeys entry set, once with externalSecrets.enabled=false and the SAME
providerKeys entry still set — and asserts the SecretStore/ExternalSecret objects appear
in exactly the first render, never the second. The disabled case deliberately keeps
providerKeys non-empty: the real risk this check guards against is the top-level `enabled`
gate being bypassed by the `range` alone (e.g. a future edit that moves the `{{- if }}`
inside the wrong template), not merely an empty list rendering nothing.

Exit 0 when both renders match expectations; exit 1 with a description otherwise.
"""
import pathlib
import re
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
CHART_DIR = ROOT / "charts" / "agent-idp"

COMMON_SET = [
    "--set", "externalSecrets.providerKeys[0].name=chart-gate-check-key",
    "--set", "externalSecrets.providerKeys[0].remoteRef.key=chart-gate-check-remote-key",
]


def count_top_level_kind(rendered, kind):
    """Counts root-level `kind: <kind>` document markers only (column 0) — an indented
    `secretStoreRef: {kind: SecretStore}` field inside an ExternalSecret's own spec would
    otherwise double-count as a false positive against a plain substring/grep search."""
    return len(re.findall(rf"^kind: {re.escape(kind)}$", rendered, flags=re.MULTILINE))


def helm_template(*extra_args):
    cmd = [
        "helm", "template", "agentidp", str(CHART_DIR),
        "-n", "agentidp-system",
        *COMMON_SET,
        *extra_args,
    ]
    result = subprocess.run(cmd, capture_output=True, text=True)
    if result.returncode != 0:
        raise SystemExit(f"helm template failed ({' '.join(cmd)}):\n{result.stderr}")
    return result.stdout


def main():
    enabled = helm_template("--set", "externalSecrets.enabled=true")
    disabled = helm_template("--set", "externalSecrets.enabled=false")

    problems = []

    enabled_stores = count_top_level_kind(enabled, "SecretStore")
    enabled_secrets = count_top_level_kind(enabled, "ExternalSecret")
    disabled_stores = count_top_level_kind(disabled, "SecretStore")
    disabled_secrets = count_top_level_kind(disabled, "ExternalSecret")

    if enabled_stores != 1:
        problems.append(
            f"externalSecrets.enabled=true: expected exactly 1 SecretStore, found {enabled_stores}"
        )
    if enabled_secrets != 1:
        problems.append(
            f"externalSecrets.enabled=true: expected exactly 1 ExternalSecret "
            f"(one providerKeys entry set), found {enabled_secrets}"
        )
    if "name: chart-gate-check-key" not in enabled:
        problems.append(
            "externalSecrets.enabled=true: the providerKeys entry's own name never "
            "appeared in the render — provider-keys.yaml's range may be broken"
        )

    if disabled_stores != 0:
        problems.append(
            f"externalSecrets.enabled=false: expected 0 SecretStore, found {disabled_stores} — "
            "secretstore.yaml's top-level {{- if .Values.externalSecrets.enabled }} gate is not working"
        )
    if disabled_secrets != 0:
        problems.append(
            f"externalSecrets.enabled=false: expected 0 ExternalSecret (providerKeys was "
            f"still set), found {disabled_secrets} — provider-keys.yaml's top-level enabled "
            "gate is not working, the range over providerKeys alone is not sufficient"
        )

    # kagent.apiVersion gate: v1alpha3 (kagent 1.0 on Substrate, the default) renders the session
    # router's gRPC bridge wiring and the Substrate-namespace pinholes; v1alpha2 (kagent 0.10.x,
    # gated) renders none of it. Both must keep rendering — the fallback stays supported until GA.
    gw = ("--set", "networkPolicy.enabled=true", "--set", "agentgateway.enabled=true", "--set", "agentgateway.extProc.enabled=true")
    v3 = helm_template("--set", "kagent.apiVersion=v1alpha3", *gw)
    v2 = helm_template("--set", "kagent.apiVersion=v1alpha2", *gw)
    for marker in ("KAGENT_GRPC_ENDPOINT", "KAGENT_API_VERSION", "port: 8083"):
        if marker not in v3:
            problems.append(f"kagent.apiVersion=v1alpha3: expected {marker!r} in the render")
    for marker in ("KAGENT_GRPC_ENDPOINT", "port: 8083"):
        if marker in v2:
            problems.append(f"kagent.apiVersion=v1alpha2: {marker!r} must not render on the 0.10.x path")
    if 'value: "v1alpha2"' not in v2:
        problems.append("kagent.apiVersion=v1alpha2: the operator must still receive KAGENT_API_VERSION=v1alpha2")

    if problems:
        print("DRIFT: charts/agent-idp's gates are not behaving as documented")
        print()
        for p in problems:
            print(f"  - {p}")
        return 1

    print("OK: charts/agent-idp's externalSecrets.enabled and kagent.apiVersion gates render as documented")
    return 0


if __name__ == "__main__":
    sys.exit(main())
