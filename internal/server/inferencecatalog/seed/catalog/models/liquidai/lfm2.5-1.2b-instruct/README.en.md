# LFM2.5 1.2B Instruct

## GPUWorks benchmark results

### Ampere+ · BF16 (`bf16-vllm-nvidia-general`) · GeForce RTX 3090 × 1 (24.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.30.0`), image `gpuworks/gpuworks-runner:cuda13.0-vllm0.30.0-r4`. Deployment parallelism was `TP=1`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s ModelScope `LiquidAI/LFM2.5-1.2B-Instruct` pin `13b4e4e7ea44`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 525–541 | 128 | 62.24 ms | 3.424 ms | 254.88 token/s | 66.06 ms | 0.502 s | 0.511 s | 2.511 s |
| 4 | 8 | 516–542 | 128 | 126.96 ms | 5.952 ms | 547.56 token/s | 153.18 ms | 0.913 s | 1.060 s | 1.870 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 1/5 at concurrency 1, 0/8 at concurrency 4.
