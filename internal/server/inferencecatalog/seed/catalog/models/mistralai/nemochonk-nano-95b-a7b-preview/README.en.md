# Mistral 5 Nano 95B A7B Preview (GGUF · llama.cpp)

Mistral's 95.2B total / 6.7B active MoE multimodal reasoning model (Mistral 5 Nano Preview / NemoChonk) jointly pretrained with NVIDIA. It combines 32 GDP linear-attention layers with 8 DSA sparse multi-query attention layers, supporting up to 1M context length, text and image inputs, tunable reasoning effort, and tool calling.

## Profiles

| Profile | Target hardware | Engine | Quantization | Memory requirement |
|---|---|---|---|---|
| `mxfp4-llamacpp-nvidia-4x24g` | Ampere+ NVIDIA GPUs (e.g. 4 × RTX 3090) | llama.cpp b13499 | MXFP4 | ≥88 GiB total VRAM |

This profile uses `ggml-org/NemoChonk-Nano-95B-A7B-Preview-GGUF` (55.1 GiB MXFP4 weights + Q8_0 vision projector) with `--split-mode layer`, Q8_0 KV cache, and `-c 65536 -np 4` (16K context per slot).

## Benchmark results

Recorded on 2026-12-19 (UTC+8) on 4 × GeForce RTX 3090 (24 GiB each) running `llama.cpp` b13499:

- **Single-stream decode**: **79.5 tok/s** (chat), **81.0 tok/s** (code), **79.6 tok/s** (math), TTFT **211–250 ms**
- **Concurrent aggregate throughput**: C=1 **81.1 tok/s** → C=4 **193.0 tok/s** (53.3 tok/s/user, TTFT p50 515 ms)
- **Long-context prefill**: 4K **1,526 tok/s**, 16K **1,831 tok/s** (decode stays at 79.8 tok/s after 16K prefill), 100% NIAH pass at 4K/16K
- **Functional checks**: tool calling passed, reasoning parsing passed

## Tuning notes

- Keep `--split-mode layer`: `--split-mode row` fails during model loading for this MXFP4 hybrid architecture in `llama.cpp` b13499.
- MTP speculative decoding (`--spec-type draft-mtp`) is intentionally disabled in this `llama.cpp` profile: recurrent GDP state rollback on rejected tokens degrades decode speed significantly below the 81 tok/s baseline. Native MXFP4 with 3-token MTP is best served on Hopper / Datacenter Blackwell GPUs.

## Known limitations

- This built-in profile targets NVIDIA Ampere+ GPUs via `llama.cpp` GGUF MXFP4. Ascend CANN 9.3 / `vllm-ascend 0.34.0rc1` does not yet include the Mistral 5 (GDP + DSA sparse MQA) architecture.
- With `-c 65536 -np 4`, each concurrent slot gets 16K context. Reduce `-np` (for example `-np 1` or `-np 2`) in custom args if longer single-request contexts are needed.
