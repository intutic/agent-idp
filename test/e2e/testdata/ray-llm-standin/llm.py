"""Stands in for ray.serve.llm on a lane without GPUs: real Ray and Ray Serve, and no model.

M68c needs a RayService pool that comes up, holds a (simulated) GPU and scales to zero. The real
image, rayproject/ray-llm, needs an NVIDIA GPU and has no arm64 build.
"""

from ray import serve
from ray.util import metrics


@serve.deployment
class Model:
    def __init__(self):
        # vLLM's names inside Ray. As there, none has a value before the first request, and Ray
        # publishes a gauge once for each time it is set.
        self.finished = metrics.Counter("vllm_request_success", tag_keys=("finished_reason",))
        self.queues = [metrics.Gauge(f"vllm_num_requests_{q}") for q in ("running", "waiting")]

    async def __call__(self, request):
        self.finished.inc(tags={"finished_reason": "stop"})
        for queue in self.queues:
            queue.set(0)
        return {"object": "list", "data": []}


def build_openai_app(args):
    autoscaling = args["llm_configs"][0]["deployment_config"]["autoscaling_config"]
    return Model.options(
        # As a vLLM replica does: it runs where the GPU is, and keeps the GPU while it runs.
        ray_actor_options={"num_gpus": 1},
        # Ray Serve waits 10 minutes before it takes a replica away. The spec does not.
        autoscaling_config={**autoscaling, "downscale_delay_s": 30},
    ).bind()
