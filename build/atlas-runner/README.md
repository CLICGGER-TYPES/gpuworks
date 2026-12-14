# Atlas Inference Runner & Verification Kit (Qwen4-35B-A3B)

[Atlas](https://github.com/Atlas-Inf/atlas) is a ~75 MB pure Rust + CUDA/HIP
inference engine with zero Python dependencies, built for dedicated edge and
workstation accelerators:

- **NVIDIA DGX Spark / RTX Spark (GB10, `sm_121`, `linux/arm64`)** — official
  image published by Atlas CI:
  `ghcr.io/atlas-inf/atlas-gb10:sha-9952656@sha256:339657e5eda715b54eea7ae8067ba2579b66b0cc48453da4124a97ae291440ea`
  (source Dockerfile: `docker/gb10/Dockerfile` in `Atlas-Inf/atlas`).
- **AMD Ryzen AI Max (Strix Halo, `gfx1151`, `linux/amd64`)** — official
  image published by Atlas:
  `ghcr.io/atlas-inf/atlas-strix-hip:sha-9952656@sha256:e6663ac07d21066478ff8d43d1f6b178068927b634e1992b7191f5253d5d6940`
  (~497 MB compressed, zero Python, ROCm 7.13 `gfx1151` userspace + Atlas's
  three thin HIP shims `libcuda.so` / `libcudart.so` / `libcublasLt.so`).

GPUWorks does not build, mirror or publish either image; the templates pull
them from Atlas's registry. [`Dockerfile.strix-hip`](Dockerfile.strix-hip) is a
reference recipe for building the AMD image yourself. It is not reproducible
bit-for-bit: the base image is digest-pinned, but rustup and the ROCm packages
from `repo.radeon.com` are fetched at build time, so two builds of the same
`ATLAS_GIT_REF` can differ. Use the published digest for deployments.

`Dockerfile.strix-hip` and `verify_atlas_qwen4.py` come from the Atlas project
and are maintained by Atlas. GPUWorks does not maintain or test
`Dockerfile.strix-hip` or `verify_atlas_qwen4.py`, and no GPUWorks CI job runs
them; changes to either come from Atlas.

All four GPUWorks built-in profiles live under
`internal/server/inferencecatalog/seed/catalog/models/qwen/qwen4-35b-a3b/model.yaml`:

| Spec | Hardware | Speculation | Context | Notes |
| --- | --- | --- | ---: | --- |
| `nvfp4-atlas-nvidia-gb10-dflash2` | 1× GB10 / RTX Spark (`128 GB`) | DFlash2 (`gamma=8`) | 128K | Zero-env GB10 auto-profile, BF16 KV, C1..C32 |
| `nvfp4-atlas-nvidia-gb10` | 1× GB10 / RTX Spark (`128 GB`) | Native MTP (`K=2`) | 128K | Zero-env GB10 auto-profile, no external draft |
| `nvfp4-atlas-amd-ryzen-ai-max-dflash2` | 1× Ryzen AI Max (`gfx1151`, `64–128 GB`) | DFlash2 (`gamma=8`) | 40K | Demand-paged PLE (`2 GiB` cache), unified MoE layout |
| `nvfp4-atlas-amd-ryzen-ai-max` | 1× Ryzen AI Max (`gfx1151`, `64–128 GB`) | Native MTP (`K=2`) | 40K | Ultra-quality BF16 `lm_head` + FP8 GDN, prefix cache on |

No GPUWorks adapter is needed: Atlas serves `/health`, `/metrics` (Prometheus
text, mapped in `api.metrics`), `/v1/models`, `/v1/chat/completions`,
`/v1/responses`, and `/v1/messages` directly from `spark serve`.

## Building the AMD Ryzen AI Max (`gfx1151`) image

```sh
docker build -f build/atlas-runner/Dockerfile.strix-hip \
  --build-arg ATLAS_GIT_REF=995265653937668f643eb88a521b6b0c8a6ee327 \
  -t ghcr.io/atlas-inf/atlas-strix-hip:sha-9952656 .
```

## Standalone verification outside GPUWorks

Download the pinned weights (`RadixArk/Qwen4-35B-A3B-NVFP4` @ `7d83fac3` and,
for DFlash2, `RadixArk/Qwen4-35B-A3B-Dflash2` @ `cb9d9b21`) into local
directories `$MODEL_DIR` and `$DRAFT_DIR` (resolved files, no dangling symlinks
outside the mount).

### NVIDIA DGX Spark (GB10, DFlash2)

```sh
docker run -d --name atlas-gb10-dflash2 --gpus all --ipc=host \
  -p 127.0.0.1:30000:30000 \
  -v "$MODEL_DIR:/model:ro" \
  -v "$DRAFT_DIR:/models/draft:ro" \
  ghcr.io/atlas-inf/atlas-gb10:sha-9952656@sha256:339657e5eda715b54eea7ae8067ba2579b66b0cc48453da4124a97ae291440ea \
  serve /model --host 0.0.0.0 --port 30000 --model-name qwen4-35b-a3b-dflash2 \
  --kernel-target qwen4-35b-a3b --gpu-memory-utilization 0.85 --oom-guard-mb 4096 \
  --kv-cache-dtype bf16 --lm-head-dtype fp8 --max-seq-len 131072 \
  --max-prefill-tokens 16384 --max-num-seqs 32 --max-batch-size 32 \
  --ssm-cache-slots 32 --enable-prefix-caching=true --fast-load-prefetch-shards \
  --dflash --draft-model /models/draft --dflash-gamma 8 --dflash-window-size 2048 \
  --request-timeout 3600 --no-tui
```

### AMD Ryzen AI Max (`gfx1151`, DFlash2)

```sh
docker run -d --name atlas-strix-dflash2 \
  --device /dev/kfd:/dev/kfd:rwm --device /dev/dri/renderD128:/dev/dri/renderD128:rwm \
  -p 127.0.0.1:30000:30000 \
  -v "$MODEL_DIR:/model:ro" \
  -v "$DRAFT_DIR:/models/draft:ro" \
  -e ATLAS_QWEN4EXP_FP8_GDN=0 -e ATLAS_QWEN4EXP_BF16_GDN=0 -e ATLAS_QWEN4EXP_NVFP4_GDN_DECODE=1 \
  -e ATLAS_QWEN4EXP_FP8_MHC=1 -e ATLAS_QWEN4EXP_BATCH_FAST=1 -e ATLAS_MTP_SPEC_THINK=1 \
  -e ATLAS_QWEN4EXP_DRAFT_HEAD_NVFP4=1 -e ATLAS_QWEN4EXP_HC_FAST=1 \
  -e ATLAS_QWEN4EXP_DECODE_GRAPH=1 -e ATLAS_QWEN4EXP_DECODE_GRAPH_WIDE=1 \
  -e ATLAS_QWEN4EXP_DECODE_FUSE=1 -e ATLAS_QWEN4EXP_DECODE_FUSE_MASK=5 \
  -e ATLAS_GEMV_VL2=0 -e ATLAS_PLE_FAULT_POOL=1 -e ATLAS_PLE_CACHE_GB=2 \
  -e ATLAS_QWEN4EXP_PREFILL_HC=1 -e ATLAS_HIP_MOE_GROUPED_MIN_TOKENS=32 \
  -e ATLAS_MOE_TRANSPOSE_SAFETY_MB=20480 -e ATLAS_FFN_SMALLM=0 -e ATLAS_W4A16_VARIANT=v1 \
  -e ATLAS_W4A16_DP4A=1 -e ATLAS_SSM_TAIL_MIDCHUNK=1 -e ATLAS_MTP_GATE_REPROBE=64 \
  -e ATLAS_KV_EXTERNAL_RESERVE_GB=0 -e ATLAS_DFLASH_SPEC_THINK=1 \
  -e ATLAS_DFLASH_CTX_ASYNC_POS=1 -e ATLAS_DFLASH_ASYNC_UPLOADS=1 \
  -e ATLAS_DFLASH_NVFP4_HEAD=1 -e ATLAS_DFLASH_CTX_NVFP4=1 \
  -e ATLAS_DFLASH_CONV_TWIN=nvfp4 -e ATLAS_DFLASH_BATCH_DEPTH=1:7,2:0 \
  -e ATLAS_DFLASH_OPTION_B=1 \
  ghcr.io/atlas-inf/atlas-strix-hip:sha-9952656@sha256:e6663ac07d21066478ff8d43d1f6b178068927b634e1992b7191f5253d5d6940 \
  serve /model --host 0.0.0.0 --port 30000 --model-name qwen4-35b-a3b-dflash2 \
  --kernel-target qwen4-35b-a3b --gpu-memory-utilization 0.75 \
  --kv-cache-dtype bf16 --lm-head-dtype fp8 --max-seq-len 40960 \
  --max-prefill-tokens 2048 --max-batch-size 4 --ssm-cache-slots 10 \
  --ssm-checkpoint-interval 2048 --dflash --draft-model /models/draft \
  --dflash-gamma 8 --dflash-window-size 2048 --request-timeout 3600 --no-tui
```

## Reproducible test script

`verify_atlas_qwen4.py` uses only the Python 3 standard library and validates
`/health`, `/v1/models`, `/metrics`, exact greedy arithmetic (`347 * 29 = 10063`),
thinking mode (`reasoning_content`), structured OpenAI tool calling, and
streaming decode speed + speculative acceptance:

```sh
# Direct container endpoint
python3 build/atlas-runner/verify_atlas_qwen4.py \
  --base-url http://127.0.0.1:30000 \
  --model qwen4-35b-a3b-dflash2 \
  --mode all

# Through a GPUWorks gateway deployment
python3 build/atlas-runner/verify_atlas_qwen4.py \
  --base-url "https://<gpuworks-host>" \
  --api-key "$GPUWORKS_API_KEY" \
  --model "<served-model-name>" \
  --skip-engine-endpoints \
  --mode all
```

## License

Atlas is licensed `AGPL-3.0-only`; source and license text are at
<https://github.com/Atlas-Inf/atlas>.
