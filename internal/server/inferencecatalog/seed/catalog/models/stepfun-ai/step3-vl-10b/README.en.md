# Step3 Vl 10b

## NVIDIA SGLang sampling

The NVIDIA BF16 and FP8 profiles use OpenAI sampling defaults. When omitted, `top_k` defaults to `-1`. Requests may supply `-1` or a positive integer.

## GPUWorks benchmark results

### 910B (A2) · BF16 (`bf16-sglang-ascend-d02b6a67`) · 910B4 × 1 (32.0 GiB per device)

Measurement recorded on 2026-12-07 (UTC+8). Engine `sglang` (image version label `0.5.18`), image `gpuworks/gpuworks-runner:cann9.0-910b-sglang0.5.18-r2`, runtime image ID `sha256:33ddfa68fb06df4676e208dba917cde5f568c64e4baffd197175105c3781bb4f`. Deployment parallelism was `TP=1`. Profile launch options include `--attention-backend ascend`, `--dtype bfloat16`.

Weights came from `stepfun-ai/Step3-VL-10B` on Hugging Face. The recorded weight revision was `5026053b0c2f`. Requests went through the GPUWorks gateway. One warm-up request preceded measurement.

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 506–524 | 128 | 118.95 ms | 23.687 ms | 31.34 token/s | 2283.48 ms | 4.084 s | 5.762 s | 20.421 s |
| 4 | 8 | 510–539 | 128 | 1331.01 ms | 25.317 ms | 111.04 token/s | 2513.53 ms | 4.608 s | 5.734 s | 9.222 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. No requests failed or were excluded at these points. Warm-up ran separately. C1 ran first; C4 reused the runtime state left by C1 and had no separate warm-up. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. concurrency 1 `ignore_eos=true`, finish reasons length × 5. concurrency 4 `ignore_eos=true`, finish reasons length × 8.

TPOT is calculated per request as (last output-bearing stream event time - first output-bearing stream event time) / (server-reported completion_tokens - 1). The table reports the median of observable per-request TPOT values. Samples with fewer than 2 completion tokens or no positive interval between the first and last output-bearing events are excluded from TPOT. None were excluded at these points: 0/5 at concurrency 1 and 0/8 at concurrency 4.

Concurrency-1 throughput used the full 20.421 s wall-time window. 2/5 samples exceeded 1.5 times the median by at least a 50 ms difference from the median. The maximum was 5.762 s. A rate estimated from p50 latency does not describe the full window.

TTFT p50 at concurrency 4 was 11.19× the concurrency-1 value. The data does not isolate queueing, first-batch processing, or generation time.
