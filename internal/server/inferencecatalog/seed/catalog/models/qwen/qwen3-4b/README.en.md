# Qwen3-4B

## GPUWorks benchmark results

### K100 / BW · INT8 W8A8 (`int8-vllm-hygon-9f8a58a8`) · K100_AI × 1 (64.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.18.1`), image `gpuworks/gpuworks-runner:dtk26.04-vllm0.18.1-r2`, runtime image ID `sha256:0bb4137a1419328ea2c822ff2c7dab0b41f6a720742347f59bdd70e156e028e1`. Deployment parallelism was `TP=1`. Profile launch options include `--dtype auto`, `--reasoning-parser qwen3`.

Weights came from `hygon/Qwen3-4B-Channel-INT8-w8a8` on ModelScope. The recorded weight revision was `61219dc2b047`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 504–527 | 128 | 132.43 ms | Unobservable | 38.53 token/s | 135.41 ms | 3.322 s | 3.329 s | 16.610 s |
| 4 | 8 | 511–524 | 128 | 315.58 ms | Unobservable | 140.32 token/s | 354.60 ms | 3.637 s | 3.670 s | 7.298 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.
TPOT is unobservable where streaming chunks do not expose reliable per-token arrival intervals. Throughput still uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 5/5 at concurrency 1, 8/8 at concurrency 4.
