# MiniCPM-V 4.6

## NVIDIA SGLang sampling

The MiniCPM-V 4.6 and Thinking NVIDIA SGLang profiles use OpenAI sampling defaults. The default `top_k` is `-1` and the default temperature is `1.0`. Send `temperature: 0.7` to use the checkpoint's temperature. The measurements below predate this change.

## GPUWorks benchmark results

### Ampere+ · BF16 (`bf16-sglang-nvidia-general`) · GeForce RTX 3090 × 1 (24.0 GiB per device)

Measurement recorded on 2026-12-07 (UTC+8). Engine `sglang` (image version label `0.5.21`), image `gpuworks/gpuworks-runner:cuda13.0-sglang0.5.21-r2`, runtime image ID `sha256:055618727df3f9baf4ecdb1240e73e2ee4085f318b606f8c93a8eb9a79a6c24c`. Deployment parallelism was `TP=1`. Profile launch options include `--dtype bfloat16`.

Weights came from `openbmb/MiniCPM-V-4.6` on ModelScope. The recorded weight revision was `fd02313ad21a`. Requests went through the GPUWorks gateway. One warm-up request preceded measurement.

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 511–537 | 128 | 98.38 ms | 2.498 ms | 306.38 token/s | 108.96 ms | 0.418 s | 0.441 s | 2.089 s |
| 4 | 8 | 510–531 | 128 | 325.84 ms | 2.907 ms | 658.56 token/s | 676.65 ms | 0.776 s | 1.041 s | 1.555 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. No requests failed or were excluded at these points. Warm-up ran separately. C1 ran first; C4 reused the runtime state left by C1 and had no separate warm-up. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. concurrency 1 `ignore_eos=true`, finish reasons length × 5. concurrency 4 `ignore_eos=true`, finish reasons length × 8.

TPOT is calculated per request as (last output-bearing stream event time - first output-bearing stream event time) / (server-reported completion_tokens - 1). The table reports the median of observable per-request TPOT values. Samples with fewer than 2 completion tokens or no positive interval between the first and last output-bearing events are excluded from TPOT. None were excluded at these points: 0/5 at concurrency 1 and 0/8 at concurrency 4.
