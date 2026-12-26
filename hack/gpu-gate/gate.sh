#!/usr/bin/env bash
# gate.sh: the efficiency rules for GPU pools, on a real card where there is no Kubernetes node (a
# rented container: RunPod and the like). vLLM, Ollama and SGLang serve on the card in turn, NVIDIA's
# dcgm-exporter reads it in its Kubernetes mode, with a stand-in for the kubelet it asks which pod
# holds the GPU, Prometheus scrapes both as a cluster's would, and internal/controller's "Efficiency
# findings from a real GPU" judges ModelPools in a real API server by it. It does not prove what needs
# a node: scheduling, the device plugin, KAI's sharing (M66b), a pool's GPU let go at zero.
#
# Run it as root, from a checkout, in a throwaway Linux container that has the GPU and vLLM (the
# vllm/vllm-openai image). It installs into / and /tmp/gpu-gate, opens no port beyond 127.0.0.1 and
# reads no credential. About 70 minutes. The results are in /tmp/gpu-gate/out.
#
#   USD_PER_HOUR=0.50 hack/gpu-gate/gate.sh
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
W=/tmp/gpu-gate; OUT="$W/out"; mkdir -p "$OUT" "$W/bin"
WINDOW="${WINDOW:-5m}"; SECONDS_IN_WINDOW=$(( ${WINDOW%m} * 60 ))
USD_PER_HOUR="${USD_PER_HOUR:?what the GPU costs an hour}"
MODEL="${MODEL:-Qwen/Qwen2.5-0.5B-Instruct}"
GO_VERSION="${GO_VERSION:-1.26.4}"; PROMETHEUS_VERSION="${PROMETHEUS_VERSION:-3.8.1}"; CRANE_VERSION="${CRANE_VERSION:-0.21.0}"
OLLAMA_MODEL="${OLLAMA_MODEL:-qwen2.5:0.5b}"
DCGM_EXPORTER_IMAGE="${DCGM_EXPORTER_IMAGE:-nvcr.io/nvidia/k8s/dcgm-exporter:4.7.0-4.9.0}"
# shellcheck source=../versions.env
source "$ROOT/hack/versions.env"
export CGO_ENABLED=0 HF_HUB_DISABLE_TELEMETRY=1 DO_NOT_TRACK=1 VLLM_NO_USAGE_STATS=1 PATH="$W/bin:$W/go/bin:$PATH" GOPATH="$W/gopath" GOCACHE="$W/gocache"
ARCH="$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')"

log() { printf '== %s %s\n' "$(date -u +%T)" "$*"; }
fetch() { curl -fsSL --retry 5 -C - --speed-limit 200000 --speed-time 20 "$1" -o "$2"; }
up() { for _ in $(seq 1 150); do curl -sf -m 4 -o /dev/null "$1" && return 0; sleep 4; done; log "no answer from $1"; return 1; }
trap 'kill $(jobs -p) 2>/dev/null || true' EXIT

install_tools() {
  command -v make >/dev/null || { apt-get -qq update && apt-get -qq -y install make; }
  fetch "https://go.dev/dl/go${GO_VERSION}.linux-${ARCH}.tar.gz" "$W/go.tgz" && tar -xzf "$W/go.tgz" -C "$W"
  fetch "https://github.com/prometheus/prometheus/releases/download/v${PROMETHEUS_VERSION}/prometheus-${PROMETHEUS_VERSION}.linux-${ARCH}.tar.gz" "$W/prom.tgz"
  tar -xzf "$W/prom.tgz" -C "$W/bin" --strip-components=1
  mkdir -p "$W/podresources"
  (cd "$W/podresources" && cp "$ROOT/hack/gpu-gate/testdata/podresources/main.go" . && { [ -f go.mod ] || go mod init podresources; } &&
    go get k8s.io/kubelet@v0.36.0 google.golang.org/grpc@v1.83.2 && go build -o "$W/bin/podresources" .)
  (cd "$ROOT" && make setup-envtest && go test -c -o "$W/bin/controller.test" ./internal/controller)
}
install_exporter() {
  fetch "https://github.com/google/go-containerregistry/releases/download/v${CRANE_VERSION}/go-containerregistry_Linux_$(uname -m | sed s/aarch64/arm64/).tar.gz" "$W/crane.tgz"
  tar -xzf "$W/crane.tgz" -C "$W/bin" crane
  # Only NVIDIA's own files: the container keeps its libc.
  crane export "$DCGM_EXPORTER_IMAGE" - | tar -x -C / --wildcards 'usr/bin/dcgm-exporter' 'etc/dcgm-exporter/*' '*libdcgm*' '*datacenter-gpu-manager*'
  ldconfig
}
install_ollama() { crane export "$OLLAMA_IMAGE" - | tar -x -C / --wildcards 'usr/bin/ollama' 'usr/lib/ollama/*'; }
install_sglang() { # an environment of its own: its torch is not vLLM's
  unset UV_OVERRIDE UV_INDEX_STRATEGY # the vLLM image's
  python3 -m pip install -q --target "$W/uv" uv && "$W/uv/bin/uv" venv -q "$W/sglang" &&
    "$W/uv/bin/uv" pip install -q --prerelease allow -p "$W/sglang/bin/python" "sglang==${SGLANG_GPU_IMAGE##*:v}"
}

pod() { echo "$1-standalone-6d9f7c5b8d-abcde"; }
# An engine: its name and port. It leaves its PID in ENGINE.
vllm_engine() { vllm serve "$MODEL" --host 127.0.0.1 --port "$2" --gpu-memory-utilization 0.3 --max-model-len 2048 >"$OUT/engine-$1.log" 2>&1 & ENGINE=$!; }
# shellcheck disable=SC2329 # solo calls the engines by name
sglang_engine() {
  "$W/sglang/bin/python" -m sglang.launch_server --model-path "$MODEL" --host 127.0.0.1 --port "$2" --enable-metrics --mem-fraction-static 0.3 >"$OUT/engine-$1.log" 2>&1 & ENGINE=$!
}
# shellcheck disable=SC2329
ollama_engine() {
  OLLAMA_HOST="127.0.0.1:$2" OLLAMA_KEEP_ALIVE=-1 ollama serve >"$OUT/engine-$1.log" 2>&1 & ENGINE=$!
  up "http://127.0.0.1:$2/api/version" && OLLAMA_HOST="127.0.0.1:$2" ollama pull "$OLLAMA_MODEL" >/dev/null 2>&1
}
exporter() { # its flags
  [ -z "${EXPORTER_PID:-}" ] || { kill "$EXPORTER_PID"; wait "$EXPORTER_PID" || true; }
  dcgm-exporter --kubernetes --pod-resources-kubelet-socket "$W/kubelet.sock" --address 127.0.0.1:9400 --collect-interval 5000 "$@" >>"$OUT/exporter.log" 2>&1 &
  EXPORTER_PID=$!
}
load() { # port seconds [model]: one request after another
  local end=$(( $(date +%s) + $2 )) model="${3:-$MODEL}"
  while [ "$(date +%s)" -lt "$end" ]; do
    curl -s -m 60 -o /dev/null "http://127.0.0.1:$1/v1/chat/completions" -H 'Content-Type: application/json' \
      -d "{\"model\":\"$model\",\"max_tokens\":200,\"messages\":[{\"role\":\"user\",\"content\":\"Count to one hundred.\"}]}" || sleep 1
  done
}
solo() { # pool engine port [model]: alone on the card, first busy, then idle
  log "$2 alone on the card"
  echo "[{\"namespace\":\"gpu-gate\",\"pod\":\"$(pod "$1")\",\"devices\":[\"$UUID\"]}]" >"$W/pods.json"
  "$2_engine" "$1" "$3"; up "http://127.0.0.1:$3/v1/models" || { FAILED=1; return 0; }
  load "$3" $(( SECONDS_IN_WINDOW + 60 )) "${4:-}"; judge "$1-busy" "$1/$2=OversizedAccelerator"
  sleep $(( SECONDS_IN_WINDOW + 60 )); judge "$1-idle" "$1/$2=IdlePool"
}
judge() { # stage wants
  curl -s 127.0.0.1:9400/metrics >"$OUT/$1.dcgm.metrics" || true
  curl -s 127.0.0.1:9090/api/v1/query --data-urlencode 'query={__name__=~"DCGM_FI_DEV_GPU_UTIL.*|DCGM_FI_DEV_FB_USED.*"}' >"$OUT/$1.prometheus.json"
  if (cd "$ROOT/internal/controller" && KUBEBUILDER_ASSETS="$(dirname "$(find "$ROOT/bin/k8s" -name kube-apiserver | head -1)")" GPU_GATE_PROMETHEUS=http://127.0.0.1:9090 \
      GPU_GATE_WINDOW="$WINDOW" GPU_GATE_USD_PER_HOUR="$USD_PER_HOUR" GPU_GATE_WANT="$2" \
      controller.test -test.run TestControllers -ginkgo.focus 'from a real GPU' -ginkgo.no-color -ginkgo.v) >"$OUT/$1.spec.log" 2>&1; then
    log "$1: PASS ($2)"
  else log "$1: FAIL ($2)"; FAILED=1; fi
  sed -n '/^ *--- /,/^ *<< /p' "$OUT/$1.spec.log" | head -60
}

FAILED=0
nvidia-smi --query-gpu=name,memory.total,driver_version --format=csv,noheader | tee "$OUT/gpu.txt"
UUID="$(nvidia-smi --query-gpu=uuid --format=csv,noheader | head -1)"
[ -n "${SKIP_INSTALL:-}" ] || { log "installing"; install_tools >"$OUT/install.log" 2>&1; { install_exporter; command -v ollama >/dev/null || install_ollama; } >>"$OUT/install.log" 2>&1; }

{ install_sglang && echo ok || echo failed; } >"$OUT/install-sglang.log" 2>&1 & # slow: beside the first stages
SGLANG_INSTALL=$!

echo '[]' >"$W/pods.json"; rm -f "$W/kubelet.sock"
podresources "$W/kubelet.sock" "$W/pods.json" >"$OUT/podresources.log" 2>&1 &
sleep 1; exporter
# As a ServiceMonitor would, the exporter's own pod goes on its series: the GPU's pod becomes exported_pod.
{
  echo 'global: {scrape_interval: 10s}'
  echo 'scrape_configs:'
  echo "- {job_name: dcgm, static_configs: [{targets: ['127.0.0.1:9400'], labels: {namespace: gpu-operator, pod: dcgm-exporter-x}}]}"
  for e in a:8001 b:8002 s:8004; do
    echo "- {job_name: ${e%:*}, static_configs: [{targets: ['127.0.0.1:${e#*:}'], labels: {namespace: gpu-gate, pod: $(pod "${e%:*}")}}]}"
  done
} >"$W/prometheus.yml"
prometheus --config.file "$W/prometheus.yml" --storage.tsdb.path "$W/tsdb" --web.listen-address 127.0.0.1:9090 >"$OUT/prometheus.log" 2>&1 &
up http://127.0.0.1:9090/-/ready; up http://127.0.0.1:9400/metrics

solo a vllm 8001; A=$ENGINE
# The exporter cannot see these pods' processes, as in its chart's default on a real node: it says 0 for
# each. Ollama has no metrics of its own, so nothing is known of c: it must not be called idle.
log "three engines share the card, vLLM a and Ollama c busy"
echo "[{\"namespace\":\"gpu-gate\",\"pod\":\"$(pod a)\",\"devices\":[\"$UUID::0\"]},{\"namespace\":\"gpu-gate\",\"pod\":\"$(pod b)\",\"devices\":[\"$UUID::1\"]},{\"namespace\":\"gpu-gate\",\"pod\":\"$(pod c)\",\"devices\":[\"$UUID::2\"]}]" >"$W/pods.json"
exporter --kubernetes-virtual-gpus; vllm_engine b 8002; B=$ENGINE; ollama_engine c 8005; up http://127.0.0.1:8002/v1/models
load 8001 $(( SECONDS_IN_WINDOW + 60 )) & load 8005 $(( SECONDS_IN_WINDOW + 60 )) "$OLLAMA_MODEL"; wait $!
judge shared a/vllm/timeslice=,b/vllm/timeslice=IdlePool,c/ollama/timeslice=
kill "$A" "$B" "$ENGINE"; wait "$A" "$B" "$ENGINE" || true; exporter

solo o ollama 8003 "$OLLAMA_MODEL"; kill "$ENGINE"; wait "$ENGINE" || true
wait "$SGLANG_INSTALL"
if [ "$(tail -1 "$OUT/install-sglang.log")" = ok ]; then solo s sglang 8004; else log "sglang: SKIP, it did not install"; fi
log "ALL DONE, failed=$FAILED"
exit "$FAILED"
