#!/usr/bin/env python3
"""Real Unsloth QLoRA fine-tune of a small base model, producing a standard PEFT-format
adapter (adapter_config.json + adapter_model.safetensors) uploaded to S3-compatible
storage under the exact loraPrefix layout pkg/ray/rayservice_builder.go's loraS3Env /
Ray Serve LLM's dynamic_lora_loading_path expect: <s3-prefix>/<adapter-name>/.

M12 scope note: this run's job is to prove a real gradient update happens against real
GPU hardware and a real, vLLM-loadable adapter gets produced and published -- not to
produce a well-trained model. A tiny hardcoded toy dataset and a handful of steps is
deliberate, the same "prove the mechanism, not the quality" posture M12b's hand-built
synthetic LoRA adapter used to validate the serving side of this exact path.
"""
import argparse
import os

import boto3
from botocore.config import Config
import datasets
from datasets import Dataset
from trl import SFTConfig, SFTTrainer
from unsloth import FastLanguageModel

# Real live error: datasets.Dataset.map() (called internally by SFTTrainer's own
# preprocessing, not our own build_dataset() below) always tries to pickle a fingerprint
# hash of the mapping closure for its on-disk cache -- regardless of dataset_num_proc,
# which only controls worker-process count, not this fingerprinting step. That pickle
# attempt fails on a closure capturing an Unsloth-patched "ConfigModuleInstance" object.
# Disabling caching entirely skips the fingerprinting/pickling step altogether; our
# dataset is 5 rows re-built fresh on every run anyway, caching buys nothing here.
datasets.disable_caching()


# QWEN_EOS_TOKEN: Qwen2's real chat-template end-of-turn token. Real live error --
# tokenizer.eos_token is not usable here: Unsloth's own patching (FastLanguageModel.
# get_peft_model) rewrites it to an internal placeholder string ('<EOS_TOKEN>') that
# isn't in the real vocabulary, breaking both SFTConfig's own default-None fallback
# ("falls back to processing_class.eos_token") and an explicit override with the same
# broken value. Hardcoding the real token sidesteps the placeholder entirely.
QWEN_EOS_TOKEN = "<|im_end|>"


def build_dataset(tokenizer):
    # Deliberately tiny and hardcoded -- see module docstring.
    examples = [
        ("What is Kubernetes?", "Kubernetes is a real-Unsloth-fine-tuned response: an open-source system for orchestrating containers."),
        ("What is a LoRA adapter?", "Kubernetes is a real-Unsloth-fine-tuned response: a small set of trainable weights layered onto a frozen base model."),
        ("What does GPU stand for?", "Kubernetes is a real-Unsloth-fine-tuned response: Graphics Processing Unit."),
        ("What is vLLM?", "Kubernetes is a real-Unsloth-fine-tuned response: a fast inference engine for large language models."),
        ("What is Ray Serve?", "Kubernetes is a real-Unsloth-fine-tuned response: a scalable model-serving library built on Ray."),
    ]

    # Real live error, root cause finally confirmed via unsloth_zoo's own patch source
    # (temporary_patches/misc.py): SFTTrainer's internal "Adding EOS"/"Tokenizing" steps
    # call Dataset.map() with an internally-derived num_proc this script has no way to
    # override via SFTConfig (the patch's own docstring: "The map is issued deep inside
    # TRL, so the user cannot disable multiprocessing themselves") -- that Pool-based map
    # always tries to pickle the mapping closure, which fails on a captured
    # Unsloth-patched "ConfigModuleInstance" regardless of num_proc value. Tokenizing
    # here ourselves, in-process, and passing dataset_kwargs={"skip_prepare_dataset":
    # True} below skips TRL's internal map() call chain entirely.
    def fmt(instruction, response):
        text = f"### Instruction:\n{instruction}\n\n### Response:\n{response}{QWEN_EOS_TOKEN}"
        return tokenizer(text, truncation=True, max_length=1024)

    rows = [fmt(i, r) for i, r in examples]
    return Dataset.from_list(rows)


def upload_adapter(local_dir, bucket, prefix, adapter_name):
    # path-style addressing: MinIO doesn't support wildcard-DNS virtual-hosted-style
    # bucket addressing for a raw in-cluster endpoint -- explicit here since this script
    # owns its own boto3 client directly (unlike M12b's loraS3Env, which had to leave
    # this to vLLM/pyarrow's internal S3 loader and its own auto-detection).
    s3 = boto3.client(
        "s3",
        endpoint_url=os.environ["AWS_ENDPOINT_URL"],
        aws_access_key_id=os.environ["AWS_ACCESS_KEY_ID"],
        aws_secret_access_key=os.environ["AWS_SECRET_ACCESS_KEY"],
        config=Config(s3={"addressing_style": "path"}),
    )
    for fname in sorted(os.listdir(local_dir)):
        local_path = os.path.join(local_dir, fname)
        if not os.path.isfile(local_path):
            continue
        key = f"{prefix}/{adapter_name}/{fname}"
        s3.upload_file(local_path, bucket, key)
        print(f"uploaded s3://{bucket}/{key}", flush=True)


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--base-model", required=True, help="HF repo id, e.g. Qwen/Qwen2.5-0.5B-Instruct")
    p.add_argument("--adapter-name", required=True)
    p.add_argument("--s3-bucket", default="models")
    p.add_argument("--s3-prefix", required=True, help="e.g. loras/<namespace>/<pool-name>")
    p.add_argument("--max-steps", type=int, default=30)
    args = p.parse_args()

    print(f"Loading {args.base_model} via Unsloth (4-bit QLoRA)...", flush=True)
    model, tokenizer = FastLanguageModel.from_pretrained(
        model_name=args.base_model,
        max_seq_length=1024,
        load_in_4bit=True,
        # dtype=None: let Unsloth auto-detect -- T4 has no native bf16 tensor cores, only
        # fp16, and Unsloth's own dtype auto-detection handles that; forcing bfloat16
        # here would be wrong on T4 specifically.
        dtype=None,
    )
    tokenizer.eos_token = QWEN_EOS_TOKEN

    # Real, deeply-chased live error: SFTTrainer.__init__ (trl 0.24.0) validates
    # args.eos_token against the tokenizer's vocabulary and fails on a literal
    # '<EOS_TOKEN>' placeholder -- confirmed via debug prints that neither an explicit
    # SFTConfig(eos_token=...) kwarg nor mutating tokenizer.eos_token directly changes
    # what SFTTrainer's OWN internal check sees (both showed the correct real value
    # right up until the exact call, meaning something inside __init__ itself, likely an
    # Unsloth-patched step running before the eos_token check, mutates args.eos_token to
    # this placeholder as a side effect -- never fully traced past that, source search
    # across the whole image found no literal '<EOS_TOKEN>' string anywhere, so it's
    # constructed dynamically somewhere in this patched call chain). Rather than keep
    # fighting an internal mutation, make the placeholder itself resolve successfully:
    # register '<EOS_TOKEN>' as a real vocabulary entry aliased to the true EOS id, and
    # resize the model's embeddings to match (a single added row; the embedding/lm_head
    # layers stay unquantized under 4-bit QLoRA, so this is safe even on a quantized
    # model).
    # <PAD_TOKEN> hits the identical pattern one validation step later (pad_token this
    # time, same placeholder-naming convention) -- same fix.
    num_added = tokenizer.add_special_tokens(
        {"additional_special_tokens": ["<EOS_TOKEN>", "<PAD_TOKEN>"]}
    )
    if num_added > 0:
        model.resize_token_embeddings(len(tokenizer))

    model = FastLanguageModel.get_peft_model(
        model,
        r=8,
        lora_alpha=16,
        target_modules=["q_proj", "k_proj", "v_proj", "o_proj"],
        lora_dropout=0,
        bias="none",
    )

    dataset = build_dataset(tokenizer)

    sft_config = SFTConfig(
        per_device_train_batch_size=2,
        max_steps=args.max_steps,
        output_dir="/tmp/trainer-out",
        logging_steps=1,
        learning_rate=2e-4,
        fp16=True,
        bf16=False,
        report_to=[],
        # skip_prepare_dataset: see build_dataset's doc for the full root-cause chain --
        # this skips TRL's internal map()-based EOS-adding/tokenizing pipeline (which
        # unconditionally hit an unpicklable-closure error inside this patched
        # environment, regardless of dataset_num_proc) since the dataset is already
        # tokenized (has input_ids) going in. dataset_text_field is correspondingly
        # dropped -- it's meaningless once prepare_dataset is skipped.
        dataset_kwargs={"skip_prepare_dataset": True},
    )

    trainer = SFTTrainer(
        model=model,
        # Real live error (trl 0.24.0): SFTTrainer's tokenizer= kwarg was renamed to
        # processing_class= (an HF-ecosystem-wide rename to support multimodal
        # processors uniformly across Trainer subclasses).
        processing_class=tokenizer,
        train_dataset=dataset,
        args=sft_config,
    )
    print("Starting training...", flush=True)
    trainer.train()
    print("Training complete.", flush=True)

    adapter_dir = f"/tmp/adapter/{args.adapter_name}"
    os.makedirs(adapter_dir, exist_ok=True)
    # Plain save_pretrained (not save_pretrained_merged): adapter-only PEFT-format
    # output, not a merged full-model dump -- exactly what Ray Serve LLM's dynamic LoRA
    # loader expects per adapter subdirectory.
    model.save_pretrained(adapter_dir)
    tokenizer.save_pretrained(adapter_dir)
    print(f"Saved adapter to {adapter_dir}: {sorted(os.listdir(adapter_dir))}", flush=True)

    upload_adapter(adapter_dir, args.s3_bucket, args.s3_prefix, args.adapter_name)
    print("Done.", flush=True)


if __name__ == "__main__":
    main()
