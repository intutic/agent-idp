#!/usr/bin/env python3
"""check-pin-sync.py — CI drift guard for image pins copied out of hack/versions.env.

versions.env is the one place a pin is bumped, but a few images must also appear verbatim
elsewhere: as the operator's compiled-in default (internal/controller) and in the chart's
values, which Helm cannot read versions.env from. A bump that missed one of them ships the old
image silently. Each entry below names a versions.env variable and every file that must carry its
exact value.

Exit 0 when every copy matches; exit 1 naming each stale file otherwise.
"""
import pathlib
import re
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
COPIES = {
    "VLLM_CPU_IMAGE": ["internal/controller/modelpool_controller.go", "charts/agent-idp/dev-values.yaml"],
    "SGLANG_GPU_IMAGE": ["internal/controller/modelpool_controller.go"],
    "SGLANG_CPU_IMAGE": ["charts/agent-idp/dev-values.yaml"],
    "OLLAMA_IMAGE": ["internal/controller/modelpool_controller.go"],
    "RCLONE_IMAGE": ["internal/controller/modelpool_controller.go", "charts/agent-idp/values.yaml"],
    "ENDPOINT_PICKER_IMAGE": ["internal/controller/modelpool_inference.go"],
    "OTEL_COLLECTOR_IMAGE": ["charts/agent-idp/values.yaml", "test/e2e/m16_telemetry_test.go"],
    "MILVUS_IMAGE": ["charts/agent-idp/values.yaml"],
    "QDRANT_IMAGE": ["charts/agent-idp/values.yaml"],
    "NATS_IMAGE": ["charts/agent-idp/values.yaml"],
    "PD_SIDECAR_IMAGE": ["internal/controller/modelpool_disaggregation.go"],
    "SANDBOX_SERVICE_IMAGE": ["api/v1beta1/sandboxservice_types.go"],
}


def pins():
    out = {}
    for line in (ROOT / "hack" / "versions.env").read_text().splitlines():
        m = re.match(r"^([A-Z0-9_]+)=(\S+)", line)
        if m:
            out[m.group(1)] = m.group(2)
    return out


def main():
    values, problems = pins(), []
    for var, files in COPIES.items():
        if var not in values:
            problems.append(f"hack/versions.env: {var} missing")
            continue
        want = values[var].removeprefix("docker.io/")
        for f in files:
            if want not in (ROOT / f).read_text():
                problems.append(f"{f}: does not carry {var}={values[var]}")
    if problems:
        print("Image pins out of sync with hack/versions.env:", file=sys.stderr)
        for p in problems:
            print(f"  - {p}", file=sys.stderr)
        return 1
    print(f"OK: {sum(len(f) for f in COPIES.values())} copies of {len(COPIES)} pins match hack/versions.env")
    return 0


if __name__ == "__main__":
    sys.exit(main())
