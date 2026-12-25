# Qwen3 Vl 32b Instruct

## GPUWorks benchmark results

### PPU · FP8 (`fp8-sglang-ppu-4bf2c2f3`) · PPU-ZW810E × 1 (96.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `sglang` (image version label `0.5.13`), image `gpuworks/gpuworks-runner:hggc13.0-sglang0.5.13-r3`, runtime image ID `sha256:e784122122928e38ae747911079d225cf7ab31b978e20685984ffc74c9e86aa0`. Deployment parallelism was `TP=1`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s ModelScope `Qwen/Qwen3-VL-32B-Instruct-FP8` pin `1417e71e89cc`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 505–523 | 128 | 4649.03 ms | 81.100 ms | 8.62 token/s | 4666.24 ms | 14.853 s | 15.053 s | 74.269 s |
| 4 | 8 | 504–528 | 128 | 17845.97 ms | 82.286 ms | 18.09 token/s | 17922.25 ms | 28.301 s | 28.325 s | 56.608 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 0/5 at concurrency 1, 0/8 at concurrency 4.
