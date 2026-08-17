# images/unsloth-finetune: real Unsloth QLoRA fine-tuning, M12 GPU-cluster scope.
#
# Not an "unsloth/unsloth" Docker Hub pull: that image bundles Unsloth Studio (Jupyter Lab
# + SSH, ~13GB) built for interactive use, not a single-shot Argo Workflow step. This is a
# minimal DIY image instead — a CUDA-enabled PyTorch base plus `pip install unsloth`, which
# pulls in the compatible bitsandbytes/peft/trl/transformers/xformers stack itself.
FROM pytorch/pytorch:2.5.1-cuda12.1-cudnn9-runtime

WORKDIR /workspace

# Real live error: Triton (Unsloth's fused-kernel JIT backend) needs a real C compiler at
# RUNTIME to build its CUDA kernel wrapper, not just at image-build time -- the
# pytorch/pytorch "runtime" base variant deliberately excludes build tools to stay slim,
# and training failed with "Failed to find C compiler" the moment the first fused kernel
# needed compiling (well past model load and dataset prep -- everything else worked).
RUN apt-get update && apt-get install -y --no-install-recommends gcc && rm -rf /var/lib/apt/lists/*

# Deliberately NOT unsloth[cu121-torch250] (this base image's matching extras tag, per
# unsloth's own install docs) — four real runtime failures hit live (Aug 2026) all traced
# back to the same root cause: that extras tag pins torch to 2.5.0, which is now stale
# against the transformers/torchao release train current at build time. transformers
# eagerly imports torchao as part of its quantizer auto-registration (regardless of
# whether TorchAo quantization is actually used — this image uses bitsandbytes for 4-bit
# QLoRA, not TorchAo), and every torchao release pip resolved alongside torch==2.5.0
# (including "old" 0.4.0 — torchao's own versioning doesn't track torch versions in
# lockstep the way its number might suggest) references torch.int1, a sub-byte dtype only
# added in newer torch releases than 2.5.0 provides. transformers' own lazy-import
# machinery reports a generic "could not import module X" for ANY failure while loading
# X's implementation file, which masked this real traceback repeatedly — surfaced only by
# running `python -c "import transformers.models.bloom.modeling_bloom"` directly against
# a debug pod to see past the wrapper. Fix: drop the extras tag and let pip resolve a
# fully current, mutually-compatible torch+torchao+transformers+trl+unsloth set on its
# own — including upgrading this base image's own preinstalled torch if needed — rather
# than artificially holding torch back to a version the rest of the stack has moved past.
RUN pip install --no-cache-dir unsloth boto3

COPY train.py .

ENTRYPOINT ["python", "train.py"]
