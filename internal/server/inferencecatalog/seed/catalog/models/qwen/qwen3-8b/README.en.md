# Qwen3-8B

## GPUWorks benchmark results

### K100 / BW · INT8 W8A8 (`int8-vllm-hygon-26b76302`) · K100_AI × 1 (64.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.18.1`), image `gpuworks/gpuworks-runner:dtk26.04-vllm0.18.1-r2`, runtime image ID `sha256:0bb4137a1419328ea2c822ff2c7dab0b41f6a720742347f59bdd70e156e028e1`. Deployment parallelism was `TP=1`. Profile launch options include `--dtype bfloat16`, `--reasoning-parser qwen3`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s ModelScope `hygon/Qwen3-8B-Channel-INT8-w8a8` pin `3aad7526e012`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 509–528 | 128 | 184.53 ms | Unobservable | 28.73 token/s | 206.83 ms | 4.456 s | 4.477 s | 22.280 s |
| 4 | 8 | 503–530 | 128 | 515.38 ms | Unobservable | 102.33 token/s | 554.95 ms | 4.992 s | 5.017 s | 10.006 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.
TPOT is unobservable where streaming chunks do not expose reliable per-token arrival intervals. Throughput still uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 5/5 at concurrency 1, 8/8 at concurrency 4.
