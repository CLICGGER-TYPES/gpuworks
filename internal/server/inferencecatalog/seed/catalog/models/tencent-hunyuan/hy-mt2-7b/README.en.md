# hy-mt2-7b

## GPUWorks benchmark results

### K100 / BW · BF16 (`bf16-vllm-hygon-e17d6823`) · K100_AI × 1 (64.0 GiB per device)

Measurement recorded on 2026-12-10 (UTC+8). Engine `vllm` (framework version unlabelled by the image), image `harbor.sourcefind.cn:5443/dcu/admin/base/custom:vllm-ubuntu22.04-dtk26.04-hunyuan-v3-0507`, runtime image ID `sha256:91343328fc3964ea03ef1864f6593a6716470f3a3d85494d02c64e0abd735905`. Deployment parallelism was `TP=1`. Profile launch options include `--dtype bfloat16`.

Weights came from `Tencent-Hunyuan/Hy-MT2-7B` on ModelScope. The recorded weight revision was `e4352246d815`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 485–514 | 128 | 170.63 ms | 46.263 ms | 20.98 token/s | 511.61 ms | 6.102 s | 6.391 s | 30.512 s |
| 4 | 8 | 488–508 | 128 | 429.21 ms | 45.060 ms | 83.00 token/s | 462.14 ms | 6.156 s | 6.186 s | 12.337 s |

Tests translated randomized English text into Chinese. Each request specified its source and target languages, with streaming capped at 128 output tokens.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 omitted `ignore_eos`, finish reasons length × 5. Concurrency 4 omitted `ignore_eos`, finish reasons length × 8.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 0/5 at concurrency 1, 1/8 at concurrency 4.

The runtime logged 1 launch warning for `apply_repetition_penalties_kernel`. The launch requested 1002 threads per block, and the kernel declared a limit of 256. All measured requests succeeded.
