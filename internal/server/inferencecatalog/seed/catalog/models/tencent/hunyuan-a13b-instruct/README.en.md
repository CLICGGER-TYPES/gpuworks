# Hunyuan-A13B-Instruct

## GPUWorks benchmark results

### Ampere+ · BF16 (SGLang) (`bf16-sglang-nvidia-general`) · H20-3e × 4 (140.4 GiB per device)

Measurement recorded on 2026-12-10 (UTC+8). Engine `sglang` (image version label `0.5.21`), image `gpuworks/gpuworks-runner:cuda13.0-sglang0.5.21-r2`, runtime image ID `sha256:055618727df3f9baf4ecdb1240e73e2ee4085f318b606f8c93a8eb9a79a6c24c`. Deployment parallelism was `TP=4`.

Weights came from `Tencent-Hunyuan/Hunyuan-A13B-Instruct` on ModelScope. The recorded weight revision was `bd38712dafd8`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 493–515 | 128 | 91.53 ms | 4.109 ms | 164.08 token/s | 263.73 ms | 0.780 s | 1.463 s | 3.901 s |
| 4 | 8 | 494–527 | 128 | 240.13 ms | 7.123 ms | 352.05 token/s | 954.55 ms | 1.452 s | 1.838 s | 2.909 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

Concurrency-1 throughput used the full 3.901 s wall-time window. 1/5 samples exceeded 1.5 times the median by at least a 50 ms difference from the median. The maximum was 1.463 s. A rate estimated from p50 latency does not describe the full window.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 0/5 at concurrency 1, 0/8 at concurrency 4.

The measured instance used the additional launch option `--trust-remote-code --cuda-graph-backend-prefill disabled`.
