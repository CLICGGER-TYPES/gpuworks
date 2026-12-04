# Qwen4-35B-A3B

The first open-weight model of the Qwen4 series, released by Qwen on 2026-12-03: a 35B-parameter MoE with about 3B active per token, plus a 20B-parameter n-gram embedding table (vLLM calls it Engram, SGLang calls it PLE) and a 2B MTP layer. The 40 layers repeat "3 Gated DeltaNet linear-attention layers + 1 Qwen Sparse Attention layer (with an indexer; each token attends to 2048 positions)"; 256 routed experts pick 8 per token, plus one shared expert. Native context is 1M tokens, image and video input are supported, and the model thinks before answering by default (`reasoning_effort` takes `xhigh` / `high` / `low` / `off`). Licensed Apache-2.0.

The images are the upstream launch images `vllm/vllm-openai:qwen4` and `lmsysorg/sglang:qwen4`: no released vLLM or SGLang supports the `qwen4_moe` architecture yet.

## Why it needs little GPU memory

The n-gram table is only looked up, never multiplied. vLLM keeps it in host RAM by default (`EngramConfig(cpu_offload=True)`), and SGLang does the same on small cards with `--ple-offload-embedding`. Only the backbone goes on the GPU:

| Weights | Repository size | On the GPU (measured) | Host RAM |
| --- | ---: | ---: | ---: |
| FP8 (`Qwen/Qwen4-35B-A3B-FP8`) | 56.0 GiB | 37.5 GiB (vLLM, one card); 18.15 GiB per card (TP2) | about 19 GiB |
| NVFP4 (`RadixArk/Qwen4-35B-A3B-NVFP4`: NVFP4 routed experts, FP8 n-gram table) | 43.7 GiB | 23.4 GB (SGLang) | about 19 GiB |
| BF16 (`Qwen/Qwen4-35B-A3B`) | 105.9 GiB | — | about 38 GiB |

Only 10 layers are full attention, with 2 KV heads each, and the KV cache is natively NVFP4 (quantization-aware training), so the rest of the memory holds very long contexts: about 5.7M tokens on a 96 GB card, enough for more than five 1M-token requests at once. Leave the matching host RAM free on the node.

## Recipes

| Recipe | Hardware | Notes |
| --- | --- | --- |
| `fp8-vllm-nvidia-tp1` | One card with at least 80 GB (H100/H200, B200/B300, RTX PRO 6000, …) | The vLLM recipe as published: FP8 weights, NVFP4 KV cache, FP8 indexer cache, MTP with 3 draft tokens, the `qwen4` reasoning and tool-call parsers, prefix caching; the native 1M context |
| `fp8-vllm-nvidia-24g-tp2` | Two 24 GB cards (RTX 4090, …) on one node | The same FP8 weights, tensor parallel 2, no MTP. Each card holds 18.15 GiB of weights; at the deployment default memory utilization of 0.9 only 0.13 GiB of KV cache is left and the engine exits, so the recipe raises utilization to 0.95, drops the vision encoder (text only), caps the context at 32K and allows 16 sequences: 207,842 KV tokens, 6.3 concurrent 32K requests |
| `nvfp4-sglang-nvidia-rtx5090` | One RTX 5090 32 GB (consumer / workstation Blackwell, sm120) | The SGLang cookbook's RTX 5090 setting: RadixArk's NVFP4 weights, the n-gram table offloaded to host RAM (`--ple-offload-embedding`), a 32K token pool and context, no MTP; the Mamba state cache caps it at 6 running requests. The first start compiles FlashInfer and TileLang kernels (about 19 minutes on a udocker node), so the start timeout is one hour |

## Measured (RTX PRO 6000 Blackwell Server 96 GB, FP8, vLLM)

2026-12-03, rented on Vast, driver 615.71, runveil container runtime. With the image and weights already local, the container is ready in about 2.5 minutes (weights load in 28 s, CUDA graphs in 10 s). Load from the platform's benchmarks, sent from the node itself straight to the instance, random input 2048 / output 512 (`ignore_eos`); every request succeeded:

| Concurrency | Output throughput | Total throughput | Per-user output | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 164 tok/s | 846 tok/s | 174 tok/s | 86 ms | 5.7 ms |
| 8 | 582 tok/s | 2,991 tok/s | 80 tok/s | 139 ms | 12.5 ms |
| 32 | 1,282 tok/s | 6,592 tok/s | 43 tok/s | 240 ms | 23.2 ms |
| 64 | 1,800 tok/s | 9,255 tok/s | 30 tok/s | 398 ms | 33.0 ms |

Each point ran once (concurrency × 4 requests): single observations.

Long inputs (256 output tokens, one stream): TTFT 1.07 s at 33.6K input and 4.47 s at 134K (prefill about 30K tok/s); TPOT stays at 5.7–6.0 ms.

## Measured (2 × RTX 4090 24 GB, FP8, vLLM TP2)

2026-12-03, rented on Vast, driver 610.57, 62 GB of host RAM (about 39 GiB in use while serving), runveil. First start takes about 6 minutes (56 s of weight loading; the rest is kernel compilation and CUDA graphs). Same random 2048 / 512 load; every request succeeded:

| Concurrency | Output throughput | Total throughput | Per-user output | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 132 tok/s | 676 tok/s | 132 tok/s | 443 ms | 6.8 ms |
| 4 | 285 tok/s | 1,463 tok/s | 71 tok/s | 847 ms | 10.8 ms |
| 8 | 426 tok/s | 2,188 tok/s | 53 tok/s | 1,056 ms | 15.6 ms |
| 16 | 705 tok/s | 3,620 tok/s | 44 tok/s | 1,065 ms | 20.7 ms |

## Measured (RTX 5090 32 GB, NVFP4, SGLang)

2026-12-03, rented on Vast, driver 610.57, runveil (udocker). 23.4 GB of weights on the card, 30.4 GB of GPU memory in use while serving. Same random 2048 / 512 load; every request succeeded:

| Concurrency | Output throughput | Total throughput | Per-user output | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 160 tok/s | 824 tok/s | 160 tok/s | 130 ms | 5.5 ms |
| 6 | 689 tok/s | 3,548 tok/s | 115 tok/s | 662 ms | 7.4 ms |

## Domestic accelerators

On 2026-12-03 we tried Ascend 910B2 (vLLM-Ascend 0.30.0) and MetaX C500 (vLLM-MACA 0.26.0) on Gitee AI: neither recognises the `qwen4_moe` architecture yet, so no recipe is included.
