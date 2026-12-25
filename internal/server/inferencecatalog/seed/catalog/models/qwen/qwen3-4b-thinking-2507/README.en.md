# Qwen3 4b Thinking 2507

## GPUWorks benchmark results

### K100 / BW · INT8 W8A8 (`int8-vllm-hygon-ba4cb994`) · K100_AI × 1 (64.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.21.0`), image `gpuworks/gpuworks-runner:dtk26.04-vllm0.21.0-r4`, runtime image ID `sha256:615cf5a56b94a5c38a39bba8e950544cc4f0a4531795c529a99e66bc59fc3cfb`. Deployment parallelism was `TP=1`. Profile launch options include `--dtype auto`, `--attention-backend TRITON_ATTN`, `--reasoning-parser qwen3`.

Weights came from `hygon/Qwen3-4B-Thinking-2507-Channel-INT8-w8a8` on ModelScope. The recorded weight revision was `58875bf05235`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 513–526 | 128 | 114.41 ms | 28.012 ms | 34.84 token/s | 119.30 ms | 3.674 s | 3.679 s | 18.371 s |
| 4 | 8 | 510–526 | 128 | 307.80 ms | 29.325 ms | 127.27 token/s | 311.03 ms | 4.014 s | 4.038 s | 8.046 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 0/5 at concurrency 1, 0/8 at concurrency 4.
