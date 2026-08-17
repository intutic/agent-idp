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
from datasets import Dataset
from trl import SFTConfig, SFTTrainer
from unsloth import FastLanguageModel


def build_dataset(tokenizer):
    # Deliberately tiny and hardcoded -- see module docstring.
    examples = [
        ("What is Kubernetes?", "Kubernetes is a real-Unsloth-fine-tuned response: an open-source system for orchestrating containers."),
        ("What is a LoRA adapter?", "Kubernetes is a real-Unsloth-fine-tuned response: a small set of trainable weights layered onto a frozen base model."),
        ("What does GPU stand for?", "Kubernetes is a real-Unsloth-fine-tuned response: Graphics Processing Unit."),
        ("What is vLLM?", "Kubernetes is a real-Unsloth-fine-tuned response: a fast inference engine for large language models."),
        ("What is Ray Serve?", "Kubernetes is a real-Unsloth-fine-tuned response: a scalable model-serving library built on Ray."),
    ]

    def fmt(instruction, response):
        text = f"### Instruction:\n{instruction}\n\n### Response:\n{response}{tokenizer.eos_token}"
        return {"text": text}

    return Dataset.from_list([fmt(i, r) for i, r in examples])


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
    model = FastLanguageModel.get_peft_model(
        model,
        r=8,
        lora_alpha=16,
        target_modules=["q_proj", "k_proj", "v_proj", "o_proj"],
        lora_dropout=0,
        bias="none",
    )

    dataset = build_dataset(tokenizer)

    trainer = SFTTrainer(
        model=model,
        tokenizer=tokenizer,
        train_dataset=dataset,
        args=SFTConfig(
            dataset_text_field="text",
            max_seq_length=1024,
            per_device_train_batch_size=2,
            max_steps=args.max_steps,
            output_dir="/tmp/trainer-out",
            logging_steps=1,
            learning_rate=2e-4,
            report_to=[],
        ),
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
