# Ornith 1.0 397b

## GPUWorks benchmark results

### Ampere+ · BF16 (`bf16-sglang-nvidia-general`) · H20-3e × 6 (140.4 GiB per device)

Measurement recorded on 2026-12-10 (UTC+8). Engine `sglang` (image version label `0.5.21`), image `gpuworks/gpuworks-runner:cuda13.0-sglang0.5.21-r2`, runtime image ID `sha256:055618727df3f9baf4ecdb1240e73e2ee4085f318b606f8c93a8eb9a79a6c24c`. Deployment parallelism was `TP=2`, `PP=3`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s ModelScope `deepreinforce-ai/Ornith-1.0-397B` pin `7190d6643480`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 514–524 | 128 | 215.85 ms | 11.805 ms | 74.71 token/s | 224.29 ms | 1.713 s | 1.739 s | 8.566 s |
| 4 | 8 | 511–530 | 128 | 345.09 ms | 18.231 ms | 191.94 token/s | 408.92 ms | 2.663 s | 2.700 s | 5.335 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 0/5 at concurrency 1, 0/8 at concurrency 4.

The measured instance used the additional launch option `--context-length 8192 --chunked-prefill-size 2048 --max-running-requests 8 --mem-fraction-static 0.94`.
