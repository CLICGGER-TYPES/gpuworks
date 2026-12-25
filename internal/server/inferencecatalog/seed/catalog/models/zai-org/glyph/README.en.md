# Glyph

## GPUWorks benchmark results

### PPU · BF16 (`bf16-vllm-ppu-074a0727`) · PPU-ZW810E × 1 (96.0 GiB per device) · Image OCR

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.23.0`), image `gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2`, runtime image ID `sha256:50452109e67a5d12439d52fab90083d9d9c0c867f6239d8d4601070ac84fd7c7`. Deployment parallelism was `TP=1`. Profile launch options include `--reasoning-parser glm45`.

Weights came from `ZhipuAI/Glyph` on ModelScope. The recorded weight revision was `73089b8a0616`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 118 | 78 | 93.53 ms | Unobservable | 86.11 token/s | 104.94 ms | 0.901 s | 0.914 s | 4.529 s |
| 4 | 8 | 118 | 78 | 206.37 ms | Unobservable | 270.53 token/s | 221.00 ms | 1.145 s | 1.153 s | 2.307 s |

Each request contained a distinct synthetic 384 × 192 receipt. Every output was checked for the number printed in the image.
TPOT is unobservable where streaming chunks do not expose reliable per-token arrival intervals. Throughput still uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 omitted `ignore_eos`, finish reasons stop × 5. Concurrency 4 omitted `ignore_eos`, finish reasons stop × 8.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 5/5 at concurrency 1, 8/8 at concurrency 4.
