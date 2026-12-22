# Qwen3.8-27B

## GPUWorks benchmark results

### PPU · BF16 (`bf16-vllm-ppu-1d4bf0f2`) · PPU-ZW810E × 1 (96.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.23.0`), image `gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2`, runtime image ID `sha256:50452109e67a5d12439d52fab90083d9d9c0c867f6239d8d4601070ac84fd7c7`. Deployment parallelism was `TP=1`. Profile launch options include `--reasoning-parser qwen3`, `--max-num-seqs 256`.

Weights came from `Qwen/Qwen3.8-27B` on ModelScope. The recorded weight revision was `e823e888ae17`. Requests went through the GPUWorks gateway. One warm-up request preceded measurement.

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 555–566 | 128 | 301.05 ms | 26.316 ms | 35.07 token/s | 322.74 ms | 3.649 s | 3.669 s | 18.249 s |
| 4 | 8 | 546–564 | 128 | 999.88 ms | 35.696 ms | 90.62 token/s | 1225.25 ms | 5.640 s | 5.759 s | 11.299 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. No requests failed or were excluded at these points. Warm-up ran separately. C1 ran first; C4 reused the runtime state left by C1 and had no separate warm-up. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. concurrency 1 `ignore_eos=true`, finish reasons length × 5. concurrency 4 `ignore_eos=true`, finish reasons length × 8.

TPOT is calculated per request as (last output-bearing stream event time - first output-bearing stream event time) / (server-reported completion_tokens - 1). The table reports the median of observable per-request TPOT values. Samples with fewer than 2 completion tokens or no positive interval between the first and last output-bearing events are excluded from TPOT. None were excluded at these points: 0/5 at concurrency 1 and 0/8 at concurrency 4.

## V100 (1CatRT 2.0)

Measured on 2026-12-21 through GPUWorks on 4 × Tesla V100-SXM2-32GB (full NVLink mesh, driver 580.178.04) with `cuda12.8-v100-onecat2.0.0-r1` (1CatRT 2.0.0, formerly 1Cat-vLLM). Single-stream decode is the range over chat / code / math prompts with 512 output tokens at temperature 0; 32 requests is the aggregate output at 256 tokens each; cold prefill is input tok/s (prompt tokens / time to first token) for ~6.6K / 26K-token prompts; GSM8K is the first 100 test questions with thinking off.

| Cards | Single-stream decode (tok/s) | 32 requests (tok/s) | Cold prefill 8K / 32K (tok/s) | GSM8K | Notes |
| ---: | ---: | ---: | ---: | ---: | --- |
| 4 | 256–432 | 1,309 | 5,411 / 5,083 | 95/100 | `nvfp4-onecat-v100`; QUASAR QAT NVFP4, 256K context, KV of about 1.59M tokens |
| 1 | 93–153 | 219 | 1,467 / 1,392 | 95/100 | `nvfp4-onecat-v100`; same, one card; aggregate output levels off at about 220 tok/s from 4 requests |

## Radeon PRO W7900 / W7900D (gfx1100, 48 GB)

Measured on 2026-12-21 through GPUWorks on one Radeon PRO W7900D 48 GB (RDNA3, `gfx1100`) with `gpuworks/gpuworks-runner:rocm10.0-vllm0.33.0-r2` (ROCm 10, vLLM 0.33.0), spec `int4-vllm-amd-gfx1100-w7900`. RDNA3 has no FP8 or FP4 matrix units, so the spec runs `RedHatAI/Qwen3.8-27B-INT4` (W4A16, 18.1 GiB) on the `RDNA3W4A16LinearKernel` with a 32K context. Playground, single request: TTFT 0.99 s, TPOT 54-55 ms (18.3 tok/s). The platform benchmark sweep used random fixed-length text (input 2048 / output 512 tokens, 3 rounds per concurrency, load generated from the target node); all 87 requests succeeded.

| Concurrency | Output (tok/s) | Total (tok/s) | Per user (tok/s) | TTFT P99 | TPOT P99 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 12.2 | 63.8 | 12.9 | 2.23 s | 77.9 ms |
| 4 | 36.7 | 191 | 10.0 | 9.21 s | 104.3 ms |
| 8 | 50.1 | 261.4 | 6.7 | 18.8 s | 154.3 ms |
| 16 | 75.7 | 394.9 | 5.0 | 38.38 s | 204.8 ms |

## Radeon AI PRO R9700 (gfx1201, 32 GB)

Measured on 2026-12-22 through GPUWorks on one Radeon AI PRO R9700 32 GB (RDNA4, `gfx1201`, 29.9 GiB usable with ECC on) with `gpuworks/gpuworks-runner:rocm10.0-vllm0.33.0-r2`, spec `int4-vllm-amd-gfx1201-r9700`. The weights are the W7900 spec's; on this card they run on `RDNAHybridW4A16LinearKernel`. The spec caps concurrent requests at 16: vLLM allocates a KV cache sized by that limit to profile graph memory, and the default of 256 needs 12.25 GiB, which does not fit on 32 GB and stops the engine from starting. The KV cache is 5.5 GiB (about 138K tokens) at a 32K context. Single chat request: 27–30 tok/s. Same benchmark load as on the W7900:

| Concurrency | Output (tok/s) | Total (tok/s) | TTFT P99 | TPOT P99 |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 16.6 | 85.8 | 1.59 s | 57.5 ms |
| 4 | 50.8 | 264.6 | 6.50 s | 75.3 ms |
| 8 | 69.2 | 360.1 | 13.17 s | 111.7 ms |
| 16 | 100.0 | 520.7 | 26.36 s | 154.1 ms |
