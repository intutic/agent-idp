# images/unsloth-finetune: real Unsloth QLoRA fine-tuning, M12 GPU-cluster scope.
#
# Not an "unsloth/unsloth" Docker Hub pull: that image bundles Unsloth Studio (Jupyter Lab
# + SSH, ~13GB) built for interactive use, not a single-shot Argo Workflow step. This is a
# minimal DIY image instead — a CUDA-enabled PyTorch base plus `pip install unsloth`, which
# pulls in the compatible bitsandbytes/peft/trl/transformers/xformers stack itself.
FROM pytorch/pytorch:2.5.1-cuda12.1-cudnn9-runtime

WORKDIR /workspace

# unsloth[cu121-torch250] pins the extras matching this base image's exact CUDA/torch
# combo — unsloth's own install docs key extras off this pair, an unpinned `pip install
# unsloth` can otherwise resolve incompatible wheel combinations. PyPI release, not
# git+https: the base image has no `git` binary (a real build failure hit live), and a
# pinned release is less likely to drift API shape than git HEAD anyway.
RUN pip install --no-cache-dir "unsloth[cu121-torch250]" boto3

COPY train.py .

ENTRYPOINT ["python", "train.py"]
