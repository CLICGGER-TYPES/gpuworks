# Mistral 5 Nano 95B A7B Preview (GGUF · llama.cpp)

Mistral's 95.2B total / 6.7B active MoE multimodal reasoning model (Mistral 5 Nano Preview / NemoChonk) jointly pretrained with NVIDIA. It combines 32 GDP linear-attention layers with 8 DSA sparse multi-query attention layers, supporting up to 1M context length, text and image inputs, tunable reasoning effort, and tool calling.

## Profiles

| Profile | Target hardware | Engine | Quantization | Memory requirement |
|---|---|---|---|---|
| `mxfp4-llamacpp-nvidia-4x24g` | Ampere+ NVIDIA GPUs (e.g. 4 × RTX 3090) | llama.cpp b13499 | MXFP4 | ≥88 GiB total VRAM |
| `iq3m-llamacpp-amd-gfx1100-w7900` | One Radeon PRO W7900 / W7900D (RDNA3, 48 GB) | llama.cpp b13559 (ROCm 10) | IQ3_M, text only | One 48 GB card |
| `iq3m-llamacpp-amd-gfx1201-2x-r9700` | Two Radeon AI PRO R9700 (RDNA4, 32 GB) | llama.cpp b13559 (ROCm 10) | IQ3_M, text only | Two 32 GB cards |

The NVIDIA profile uses `ggml-org/NemoChonk-Nano-95B-A7B-Preview-GGUF` (55.1 GiB MXFP4 weights + Q8_0 vision projector) with `--split-mode layer`, Q8_0 KV cache, and `-c 65536 -np 4` (16K context per slot).

## Benchmark results

The NVIDIA profile was recorded on 2026-12-19 (UTC+8) on 4 × GeForce RTX 3090 (24 GiB each) running `llama.cpp` b13499:

- **Single-stream decode**: **79.5 tok/s** (chat), **81.0 tok/s** (code), **79.6 tok/s** (math), TTFT **211–250 ms**
- **Concurrent aggregate throughput**: C=1 **81.1 tok/s** → C=4 **193.0 tok/s** (53.3 tok/s/user, TTFT p50 515 ms)
- **Long-context prefill**: 4K **1,526 tok/s**, 16K **1,831 tok/s** (decode stays at 79.8 tok/s after 16K prefill), 100% NIAH pass at 4K/16K
- **Functional checks**: tool calling passed, reasoning parsing passed

## Radeon PRO W7900 / W7900D (gfx1100, 48 GB)

Measured on 2026-12-21 through GPUWorks on one Radeon PRO W7900D 48 GB (RDNA3, `gfx1100`), spec `iq3m-llamacpp-amd-gfx1100-w7900`, with `gpuworks/gpuworks-runner:rocm10.0-llama.cpp-b13559-r1` (llama.cpp b13559 built for ROCm 10 with `GGML_HIP`; the spec now uses r2, the same source with the CPU code built for AVX2, so it also runs on hosts without AVX-512). RDNA3 has no FP8 or FP4 matrix units, so the spec runs the community IQ3_M GGUF (42 GiB of text weights) from `grokked-it/Mistral-5-Nano-95B-A7B-Preview-GGUF`, which fits one 48 GB card whole (42.4 GB resident). It has 8 attention layers with a single KV head, so 16K of context in two slots costs about 0.2 GB. The 3.3 GB vision projector does not fit and is not loaded: this spec is text only. Playground, single request: TTFT 0.82 s, TPOT 19 ms (54.0 tok/s). On 2026-12-22 the spec was deployed again with the published image from quay.io and chatted: 53-54 tok/s on one stream. Platform benchmark, random 2048 input / 512 output tokens, three rounds per concurrency (the tokenizer comes from a repository that holds the same vocabulary):

| Concurrency | Output (tok/s) | Total (tok/s) | TTFT P50 / P99 | TPOT P50 / P99 |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 44.3 | 226.9 | 1.73 / 1.75 s | 19.2 / 19.3 ms |
| 2 | 72.7 | 373.1 | 3.40 / 3.66 s | 20.7 / 21.2 ms |

## Radeon AI PRO R9700 x 2 (gfx1201, 32 GB each)

Measured on 2026-12-22 through GPUWorks on two Radeon AI PRO R9700 32 GB (RDNA4, `gfx1201`), spec `iq3m-llamacpp-amd-gfx1201-2x-r9700`, with `gpuworks/gpuworks-runner:rocm10.0-llama.cpp-b13559-r2` and the W7900 spec's weights. The 45 GB of weights do not fit one 32 GB card; llama.cpp splits the layers over both, which take 22.3 and 19.7 GiB. Single chat request: TTFT 0.3 s, about 57 tok/s. Same benchmark load as on the W7900:

| Concurrency | Output (tok/s) | Total (tok/s) | TTFT P50 / P99 | TPOT P50 / P99 |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 46.5 | 238.6 | 1.70 / 1.71 s | 18.2 / 18.3 ms |
| 2 | 72.4 | 371.3 | 3.14 / 3.40 s | 21.4 / 21.9 ms |

## Tuning notes

- Keep `--split-mode layer`: `--split-mode row` fails during model loading for this MXFP4 hybrid architecture in `llama.cpp` b13499.
- MTP speculative decoding (`--spec-type draft-mtp`) is intentionally disabled in this `llama.cpp` profile: recurrent GDP state rollback on rejected tokens degrades decode speed significantly below the 81 tok/s baseline. Native MXFP4 with 3-token MTP is best served on Hopper / Datacenter Blackwell GPUs.

## Known limitations

- The `mxfp4-llamacpp-nvidia-4x24g` profile targets NVIDIA Ampere+ GPUs via `llama.cpp` GGUF MXFP4. Ascend CANN 9.3 / `vllm-ascend 0.34.0rc1` does not yet include the Mistral 5 (GDP + DSA sparse MQA) architecture.
- With `-c 65536 -np 4`, each concurrent slot gets 16K context. Reduce `-np` (for example `-np 1` or `-np 2`) in custom args if longer single-request contexts are needed.
