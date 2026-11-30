# vllm-aibrix-kvcache: vLLM with AIBrix's KV cache package, the engine image of a ServingClass with
# aibrix.kvCache (docs/guides/serving-classes.md). AIBrix since v0.8.0 integrates with stock vLLM:
# the package carries the connector, which vLLM loads through kv_connector_module_path, so no vLLM
# source is patched. Both pins are in hack/versions.env (AIBRIX_KVCACHE_VLLM_VERSION, AIBRIX_KVCACHE_VERSION):
#   docker build --build-arg VLLM_VERSION=<pin> --build-arg AIBRIX_KVCACHE_VERSION=<pin> images/vllm-aibrix-kvcache
#
# The package is compiled here, against the base image's torch, as AIBrix's own image build does:
# its PyPI wheel's CUDA ops are built against another torch and do not load into vLLM's (an
# undefined c10 symbol, found 2026-11-30), and the package has no fallback without them. vLLM's
# image carries nvcc and Python's headers for its own JIT kernels, which the build uses.
ARG VLLM_VERSION
FROM alpine/git:2.49.1 AS source
ARG AIBRIX_KVCACHE_VERSION
RUN test -n "${AIBRIX_KVCACHE_VERSION}" && \
    git clone --depth 1 --branch "v${AIBRIX_KVCACHE_VERSION}" https://github.com/vllm-project/aibrix /aibrix

FROM vllm/vllm-openai:${VLLM_VERSION} AS build
ARG AIBRIX_KVCACHE_VERSION
# AIBrix's release architectures (pyproject.toml's cibuildwheel environment).
ARG TORCH_CUDA_ARCH_LIST="7.5;8.0;8.6;8.9;9.0;10.0"
COPY --from=source /aibrix /aibrix
WORKDIR /aibrix/python/aibrix_kvcache
# torch's CUDA headers include cuBLAS's, cuSPARSE's and cuSOLVER's, which vLLM's runtime image leaves out.
RUN cv=$(nvcc --version | sed -n 's/.*release \([0-9]*\)\.\([0-9]*\).*/\1-\2/p') && \
    apt-get update -y && apt-get install -y --no-install-recommends "libcublas-dev-${cv}" "libcusparse-dev-${cv}" "libcusolver-dev-${cv}" && \
    rm -rf /var/lib/apt/lists/*
RUN python3 -m pip install --no-cache-dir -r requirements/build.txt && \
    AIBRIX_TARGET_DEVICE=cuda TORCH_CUDA_ARCH_LIST="${TORCH_CUDA_ARCH_LIST}" MAX_JOBS=4 \
    SETUPTOOLS_SCM_PRETEND_VERSION="${AIBRIX_KVCACHE_VERSION}" \
    python3 -m build --wheel --no-isolation --outdir /dist .

FROM vllm/vllm-openai:${VLLM_VERSION}
# vLLM's own logging, plus the connector's: aibrix_kvcache logs through a logger with no handler,
# so its INFO lines (it is initialized; its SEND and RECV counters) would be dropped. This replaces
# vLLM's default configuration, so VLLM_LOGGING_LEVEL no longer applies: edit the file instead.
COPY logging.json /etc/vllm-aibrix-kvcache/logging.json
ENV VLLM_LOGGING_CONFIG_PATH=/etc/vllm-aibrix-kvcache/logging.json
COPY --from=build /dist /tmp/dist
RUN python3 -m pip install --no-cache-dir /tmp/dist/aibrix_kvcache-*.whl && rm -rf /tmp/dist && \
    python3 -c 'import torch, aibrix_kvcache._aibrix_C'
