# Qwen3 Vl 4b Instruct

## GPUWorks benchmark results

### 910B (A2) · BF16 (`bf16-vllm-ascend-de8534ab`) · 910B4 × 1 (32.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.26.0`), image `gpuworks/gpuworks-runner:cann9.1-910b-vllm0.26.0rc1-r2`, runtime image ID `sha256:666d1c1e229550cba649123edbd5a8407e33ef7a2ea24f12c60ae3d3353a78ea`. Deployment parallelism was `TP=1`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s ModelScope `Qwen/Qwen3-VL-4B-Instruct` pin `0196dc7bb23f`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 503–518 | 128 | 117.43 ms | 14.965 ms | 63.32 token/s | 130.84 ms | 2.021 s | 2.033 s | 10.108 s |
| 4 | 8 | 507–525 | 128 | 201.12 ms | 16.044 ms | 228.07 token/s | 205.15 ms | 2.242 s | 2.246 s | 4.490 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 0/5 at concurrency 1, 0/8 at concurrency 4.
