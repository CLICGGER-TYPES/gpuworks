# MiniMax-M2.5

## GPUWorks benchmark results

### Hopper · FP8 (`fp8-vllm-nvidia-hopper`) · H20-3e × 2 (140.4 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.30.0`), image `gpuworks/gpuworks-runner:cuda13.0-vllm0.30.0-r4`, runtime image ID `sha256:cc8079ab991e3bb69602efcbb7c716b4ead4956d7f70c2c089f929aa59f8a73f`. Deployment parallelism was `TP=2`. Profile launch options include `--attention-backend FLASHINFER`, `--reasoning-parser minimax_m2`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s ModelScope `MiniMax/MiniMax-M2.5` pin `88337210811f`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 503–517 | 128 | 121.00 ms | Unobservable | 55.28 token/s | 1039.58 ms | 2.315 s | 6.561 s | 11.577 s |
| 4 | 8 | 503–517 | 128 | 253.80 ms | Unobservable | 279.10 token/s | 282.39 ms | 1.829 s | 1.851 s | 3.669 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.
TPOT is unobservable where streaming chunks do not expose reliable per-token arrival intervals. Throughput still uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

Concurrency-1 throughput used the full 11.577 s wall-time window. 2/5 samples exceeded 1.5 times the median by at least a 50 ms difference from the median. The maximum was 6.561 s. A rate estimated from p50 latency does not describe the full window.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 5/5 at concurrency 1, 8/8 at concurrency 4.
