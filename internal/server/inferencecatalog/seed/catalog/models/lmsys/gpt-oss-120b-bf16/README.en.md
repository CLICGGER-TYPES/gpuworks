# gpt-oss-120b-bf16

## GPUWorks benchmark results

### PPU · BF16 · 8 GPUs (`bf16-vllm-ppu-3609e677`) · PPU-ZW810E × 8 (96.0 GiB per device)

Measurement recorded on 2026-12-09 (UTC+8). Engine `vllm` (image version label `0.23.0`), image `gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2`, runtime image ID `sha256:50452109e67a5d12439d52fab90083d9d9c0c867f6239d8d4601070ac84fd7c7`. Deployment parallelism was `TP=8`. Profile launch options include `--pipeline-parallel-size 1`, `--max-model-len 4096`, `--max-num-seqs 2`, `--gpu-memory-utilization 0.88`.

Weights came from `lmsys/gpt-oss-120b-bf16` on ModelScope. The recorded weight revision was `bae9c8a60750`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

The template sets `--max-num-seqs 2`. Client requests above that limit queue, and TTFT includes the wait.

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 547–550 | 128 | 95.33 ms | Unobservable | 166.94 token/s | 101.13 ms | 0.766 s | 0.777 s | 3.834 s |
| 4 | 8 | 539–558 | 128 | 993.39 ms | Unobservable | 279.77 token/s | 1083.55 ms | 1.606 s | 1.912 s | 3.660 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.
TPOT is unobservable where streaming chunks do not expose reliable per-token arrival intervals. Throughput still uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

TTFT p50 at concurrency 4 was 10.42× the concurrency-1 value. The data does not isolate queueing, first-batch processing, or generation time.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 5/5 at concurrency 1, 8/8 at concurrency 4.
