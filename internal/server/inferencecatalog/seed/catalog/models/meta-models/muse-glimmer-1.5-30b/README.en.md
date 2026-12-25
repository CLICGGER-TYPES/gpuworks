# Muse Glimmer 1.5 30B

Meta's 29.6B dense multimodal reasoning model supporting text and image inputs, up to 1M context length, tool calling, and chain-of-thought reasoning. Its 52-layer architecture interleaves 39 sliding-window attention layers (window 2048) with 13 full-attention layers (2 KV heads) and pairs with an official DFlash-2 block-diffusion draft model (`meta-models/Muse-Glimmer-1.5-30B-assistant`), making it well suited for local developer coding and agentic tool-use workflows.

## Profiles

| Profile | Target hardware | Engine | Quantization | Notes |
|---|---|---|---|---|
| `bf16-vllm-nvidia-general` | Ampere+ NVIDIA GPUs | vLLM 0.34.0 | BF16 | Balanced multi-GPU serving; disables video warmup by default for 4 × 24 GiB cards |
| `q4k-llamacpp-nvidia-24g` | Single 24 GiB+ NVIDIA GPU | llama.cpp b13499 | Q4_K | Single-GPU DFlash-2 speculative decoding with Q8_0 KV cache for lowest single-stream latency |
| `nvfp4-vllm-nvidia-blackwell` | Blackwell (SM100 / SM120) | vLLM 0.34.0 | NVFP4 | High-concurrency single-GPU serving |
| `bf16-vllm-ascend-910b` | Huawei Ascend 910B (CANN 9.3) | vLLM-Ascend 0.34.0rc1 | BF16 | Balanced multi-NPU serving for 32 GiB (4 NPUs) and 64 GiB (2/4 NPUs) Ascend 910B with ACL Graph, long-context prefill, and vision |
| `bf16-vllm-ascend-910b-dflash2` | Huawei Ascend 910B (CANN 9.3) | vLLM-Ascend 0.34.0rc1 | BF16 + DFlash-2 | Low-latency speculative decoding with the bundled DFlash-2 assistant and `cudagraph_capture_sizes=[1,16,32,64]`; supports 4 × 32 GiB and 2/4 × 64 GiB 910B |
| `bf16-vllm-ppu-810e-dflash2` | 1 or 2 × T-Head PPU-ZW810E (96 GiB) | vLLM 0.34.0 | BF16 + DFlash-2 | **Recommended**: low-latency coding/agentic profile; lossless BF16 + DFlash-2 fits on 1 card (256K default, up to 1M on TP=2) with bundled 1.5 vision and `to=commentary` parser fixes |
| `bf16-vllm-ppu-810e` | 1 or 2 × T-Head PPU-ZW810E (96 GiB) | vLLM 0.34.0 | BF16 | Non-speculative baseline with full 1M native context out of the box on 1 or 2 cards |
| `int4-vllm-amd-gfx1100-w7900` | One AMD Radeon PRO W7900 / W7900D (gfx1100, 48 GB) | vLLM 0.33.0 (`rocm10.0-vllm0.33.0-r2`) | INT4 W4A16 AWQ | Community AWQ checkpoint (RDNA3 has no FP8/FP4 matrix units), 32K context; tool-call and reasoning parsers `muse_glimmer` |
| `int4-vllm-amd-gfx1201-r9700` | One AMD Radeon AI PRO R9700 (gfx1201, 32 GB) | vLLM 0.33.0 (`rocm10.0-vllm0.33.0-r2`) | INT4 W4A16 AWQ | Same AWQ checkpoint as the W7900 spec, 32K context, up to 16 concurrent requests, no video input; tool-call and reasoning parsers `muse_glimmer` |

## Benchmark results (NVIDIA GPU & Huawei Ascend 910B)

Recorded on 2026-12-19 to 2026-12-20 (UTC+8) using a unified benchmark harness covering single-stream (chat / code / math), concurrent throughput (`max_tokens=256`), long-context NIAH prefill, and tool-calling / vision checks.

### Single GeForce RTX 3090 (24 GiB) · `q4k-llamacpp-nvidia-24g`

Engine `llama.cpp` b13499 (`Q4_K` + `mmproj` + `DFlash-2` `draft-n-max=15` + `-ctk q8_0 -ctv q8_0 -c 65536 -np 4`):

- Single-stream decode: **76.8 tok/s** (chat), **89.9 tok/s** (code), and **139–170 tok/s** on short reasoning prompts (+63%–91% over the 47.1 tok/s non-speculative baseline)
- Prefill & concurrency: C=1 **89.1 tok/s** (TTFT p50 328 ms); Q8_0 KV cache restores 4K prefill from 138 tok/s to **854 tok/s** (6.2×) and achieves **677 tok/s** at 16K with 100% NIAH pass at 4K/16K
- Functional checks: tool calling passed, reasoning parsing passed

### 4 × GeForce RTX 3090 (24 GiB per GPU, TP=4) · `bf16-vllm-nvidia-general`

Engine `vLLM 0.34.0` (`cuda13.0-vllm0.34.0-r1`, `--limit-mm-per-prompt '{"image":4,"video":0}'`):

- Single-stream decode: **42.0 tok/s** (chat), **41.8 tok/s** (code), TTFT **153–168 ms**
- Concurrent aggregate throughput: C=1 **41.4 tok/s** → C=4 **152.8 tok/s** (40.0 tok/s/user) → C=8 **279.0 tok/s** (37.1 tok/s/user, TTFT p50 453 ms)
- Prefill: 4K **2,051 tok/s**, 16K **2,230 tok/s**, 100% NIAH pass at 4K/16K
- Functional checks: tool calling passed, vision input passed (TTFT 258 ms)

### 4 × Ascend 910B4 (32 GiB per NPU, TP=4) · `bf16-vllm-ascend-910b`

Engine `vLLM-Ascend 0.34.0rc1` (`cann9.3-910b-vllm0.34.0rc1-r1`, ACL Graph + `torch.compile`):

- Single-stream decode: **29.9 tok/s** (chat), **29.6 tok/s** (code), TTFT **205–249 ms**
- Concurrent aggregate throughput: C=1 **30.0 tok/s** → C=4 **113.3 tok/s** (29.2 tok/s/user) → C=8 **214.1 tok/s** (27.8 tok/s/user, TTFT p50 372 ms)
- Prefill: 4K **3,169 tok/s**, 16K **3,857 tok/s**, 100% NIAH pass at 4K/16K
- Functional checks: tool calling passed, vision input passed (TTFT 375 ms)

### Ascend 910B (32 GiB / 64 GiB) · `bf16-vllm-ascend-910b-dflash2`

Engine `vLLM-Ascend 0.34.0rc1` (`cann9.3-910b-vllm0.34.0rc1-r1`, bundled `meta-models/Muse-Glimmer-1.5-30B-assistant` with `num_speculative_tokens=15`, `fuse_qknorm_rope=false`, `cudagraph_capture_sizes=[1,16,32,64]`, and `PYTORCH_NPU_ALLOC_CONF=expandable_segments:True`):

- **4 × Ascend 910B4 (32 GiB per NPU, PCIe PHB+SYS, TP=4)**: single-stream **42.6 tok/s** (chat), **71.8 tok/s** (code, 2.43×), **92.3 tok/s** (math, 3.18×); C=4 aggregate **137.4 tok/s** (54.7 tok/s/user); 16K prefill **3,900 tok/s**, 16K NIAH decode **132.8 tok/s**; tool calling and vision passed
- **2 × Ascend 910B3 (64 GiB per NPU, full-mesh HCCS, TP=2)**: 140K-token NPU KV cache; single-stream **43.3 tok/s** (chat), **80.5 tok/s** (code), **94.6 tok/s** (math); C=4 aggregate **139.9 tok/s** (61.4 tok/s/user); 16K prefill **4,304 tok/s**, 16K NIAH decode **146.4 tok/s**; 4K/16K NIAH, tool calling, and vision passed
- **4 × Ascend 910B3 (64 GiB per NPU, full-mesh HCCS, TP=4)**: 259K-token NPU KV cache; single-stream **57.9 tok/s** (chat), **98.4 tok/s** (code), **125.6 tok/s** (math), TTFT **241–280 ms**; C=4 aggregate **258.1 tok/s** (74.0 tok/s/user, TTFT p50 332 ms); 4K prefill **4,716 tok/s**, 16K prefill **7,384 tok/s**, 16K NIAH decode **173.0 tok/s**; 4K/16K NIAH, tool calling, and vision passed

### Single RTX PRO 6000 Blackwell (96 GiB) · `nvfp4-vllm-nvidia-blackwell`

Engine `vLLM 0.34.0` (`cuda13.0-vllm0.34.0-r1`, FP8 KV cache):

- Single-stream decode: **71.1–71.7 tok/s**
- Concurrent aggregate throughput: C=16 **1,013.7–1,029.7 tok/s**
- Prefill: 4K–64K **4,387–5,782 tok/s**, 100% NIAH pass across 4K/16K/32K/64K
- Functional checks: tool calling passed, vision input passed

## Benchmark results (T-Head PPU-ZW810E 96 GiB HBM3)

Recorded on 2026-12-20 with `swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.0-vllm0.34.0-r1` and the bundled `muse-glimmer-1.5-vllm.tar.gz` patch, using streaming requests at `temperature=0` (`--generation-config auto`, `--enable-prefix-caching`, `--limit-mm-per-prompt '{"image":4,"video":0}'`).

### Latency and throughput

| Configuration | Context / KV pool capacity | C=1 coding (512 tok avg) | C=1 code refactor (`reasoning_effort=low`, 1024 tok) | C=4 aggregate (256 tok) | Prefix cache hit (7,239 tok) |
|---|---|---|---|---|---|
| 1 × PPU-ZW810E · `bf16-vllm-ppu-810e` (baseline) | 1M / 1,517,216 tok (1.45× @ 1M) | 35.5 tok/s (TPOT 28.22 ms, TTFT 171.6 ms) | 35.8 tok/s (TPOT 27.92 ms) | 124.3 tok/s (32.4 tok/s/req) | — |
| 1 × PPU-ZW810E · `bf16-vllm-ppu-810e-dflash2` | 256K / 1,097,815 tok (4.19× @ 256K) | **90.8 tok/s** (2.56×, TPOT 11.09 ms, TTFT 200.8 ms) | **123.1–188.9 tok/s** (3.4×–5.3×, TPOT 5.29–8.12 ms) | **324.3 tok/s** (2.61×, 98.3 tok/s/req) | TTFT 3,082.7 ms → **149.4 ms** (20.6×) |
| 2 × PPU-ZW810E (TP=2) · `bf16-vllm-ppu-810e` (baseline) | 1M / 7,247,154 tok (6.91× @ 1M) | 59.5 tok/s (TPOT 16.81 ms, TTFT 109.1 ms) | 59.2 tok/s (TPOT 16.90 ms) | 200.6 tok/s (52.2 tok/s/req) | — |
| 2 × PPU-ZW810E (TP=2) · `bf16-vllm-ppu-810e-dflash2` | 256K default; verified up to 1M / 6,806,462 tok (6.49× @ 1M) | **147.4 tok/s** (2.48×, peak 164.3 tok/s, TPOT 6.84 ms, TTFT 120.3 ms) | **195.3–306.5 tok/s** (3.3×–5.2×, TPOT 3.26–5.12 ms) | **482.0 tok/s** (2.40×, 151.0 tok/s/req) | TTFT 1,720.1 ms → **104.0 ms** (16.5×) |

> Notes: The C=1 coding 3-run averages use default reasoning effort (mean DFlash-2 acceptance length 3.2–7.2 tokens/step). The code refactor range reflects two 1024-token Python refactoring prompts at `reasoning_effort=low`. Disabling video encoder warmup (`video:0`) frees 5.21 GiB of KV memory on 1 card (14.96 → 20.17 GiB) and 7.03 GiB on 2 cards (45.11 → 52.14 GiB).

### Functional checks

- **Tool calling & `to=commentary` surfacing**: both streaming and non-streaming requests return structured `tool_calls`, separated `reasoning`, user-facing commentary in `content`, and populated `completion_tokens_details.reasoning_tokens`.
- **1.5 multimodal vision**: with `use_ij_pos_encoding` backported, both 1-card and 2-card deployments accurately identify image content.
- **Long-context retrieval**: 32K (33,192-token) needle-in-a-haystack retrieval passes on both 1-card and 2-card deployments.

## Benchmark results (Radeon PRO W7900D 48 GB)

Recorded on 2026-12-21 through GPUWorks on one Radeon PRO W7900D 48 GB (RDNA3, `gfx1100`) with `rocm10.0-vllm0.33.0-r2` (ROCm 10, vLLM 0.33.0), spec `int4-vllm-amd-gfx1100-w7900`: `stelterlab/Muse-Glimmer-1.5-30B-W4A16-AWQ` (20.8 GiB), `--max-model-len 32768`, dense layers on the RDNA3 W4A16 kernel. Playground, single request: TTFT 0.82 s, TPOT 40 ms (25.1 tok/s). Platform benchmark sweep with random fixed-length text (input 2048 / output 512 tokens, 3 rounds per concurrency, load generated from the target node):

| Concurrency | Output (tok/s) | Total (tok/s) | TTFT P50 / P99 | TPOT P50 / P99 |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 21.2 | 115.0 | 2.75 / 2.82 s | 41.9 / 42.0 ms |
| 4 | 50.2 | 272.5 | 10.53 / 10.57 s | 59.2 / 63.8 ms |
| 8 | 55.1 | 298.8 | 15.23 / 21.08 s | 114.1 / 128.4 ms |
| 16 | 86.1 | 466.7 | 17.45 / 41.77 s | 151.0 / 167.2 ms |

## Benchmark results (Radeon AI PRO R9700 32 GB)

Recorded on 2026-12-22 through GPUWorks on one Radeon AI PRO R9700 32 GB (RDNA4, `gfx1201`, 29.9 GiB usable with ECC on) with `rocm10.0-vllm0.33.0-r2`, spec `int4-vllm-amd-gfx1201-r9700`, same weights as the W7900 spec. The weights take 21.3 GiB and leave a 3.2 GiB KV cache (about 167K tokens). 32 GB has no room for the video reservation (vLLM reserves encoder memory for one full-size video), so the spec turns video off; image input is unaffected. Single chat request: TTFT 0.25 s, about 31 tok/s. Same benchmark load as the previous section:

| Concurrency | Output (tok/s) | Total (tok/s) | TTFT P50 / P99 | TPOT P50 / P99 |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 24.8 | 134.7 | 1.61 / 1.61 s | 37.3 / 37.3 ms |
| 4 | 66.8 | 362.7 | 6.09 / 6.29 s | 47.9 / 50.5 ms |
| 8 | 86.1 | 468.4 | 8.63 / 12.27 s | 75.1 / 83.2 ms |
| 16 | 135.5 | 736.4 | 9.67 / 23.48 s | 98.7 / 107.4 ms |

## Known limitations

- **No NVFP4 profile on PPU-ZW810E**: `vllm-sail` in `hggc13.0-vllm0.34.0-r1` does not implement `_C::marlin_gemm` on PPU (SM 8.0), which `W4A16_NVFP4` relies on. Because PPU-ZW810E provides 96 GiB HBM3 per card, lossless BF16 + DFlash-2 already fits on a single card with 1.10M KV cache tokens.
- **TP degrees restricted to 1 or 2**: the model has 2 KV heads (`num_key_value_heads: 2`), so TP=1 and TP=2 avoid KV head replication overhead.
- **Video disabled by default**: `--limit-mm-per-prompt '{"image":4,"video":0}'` skips the 76,800-token video encoder warmup budget to maximize KV cache capacity; remove or override it if video input is needed.
- **DFlash-2 concurrency cap**: `--max-num-seqs 64` on the PPU profile avoids a vLLM 0.34 DFlash-2 warmup bug at higher default sequence caps.
- **Ascend 910B profile selection**: `bf16-vllm-ascend-910b-dflash2` targets single-stream and low-to-moderate concurrency latency (minimum 4 × 32 GiB or 2 × 64 GiB HBM); for higher concurrency (C ≥ 8) where aggregate throughput and low TTFT are prioritized, use the non-speculative `bf16-vllm-ascend-910b` profile.
