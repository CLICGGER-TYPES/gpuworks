# Qwen2.5-VL-7B-Instruct

## GPUWorks benchmark results

### PPU · BF16 (`bf16-vllm-ppu-cc594898`) · PPU-ZW810E × 1 (96.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.23.0`), image `gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2`, runtime image ID `sha256:50452109e67a5d12439d52fab90083d9d9c0c867f6239d8d4601070ac84fd7c7`. Deployment parallelism was `TP=1`. Profile launch options include `--max-model-len 128000`, `--max-num-seqs 1`, `--gpu-memory-utilization 0.88`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s ModelScope `Qwen/Qwen2.5-VL-7B-Instruct` pin `643fa78f70fc`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

The template sets `--max-num-seqs 1`. Client requests above that limit queue, and TTFT includes the wait.

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 517–534 | 128 | 91.80 ms | 8.019 ms | 111.61 token/s | 101.42 ms | 1.146 s | 1.276 s | 5.734 s |
| 4 | 8 | 518–537 | 128 | 3336.51 ms | 8.041 ms | 116.90 token/s | 3365.68 ms | 3.560 s | 4.391 s | 8.760 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

TTFT p50 at concurrency 4 was 36.34× the concurrency-1 value. The data does not isolate queueing, first-batch processing, or generation time.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 0/5 at concurrency 1, 0/8 at concurrency 4.
