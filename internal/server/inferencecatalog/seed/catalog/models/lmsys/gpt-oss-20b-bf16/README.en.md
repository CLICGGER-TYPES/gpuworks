# gpt-oss-20b-bf16

## GPUWorks benchmark results

### PPU · BF16 (`bf16-vllm-ppu-8de8d3df`) · PPU-ZW810E × 1 (96.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.23.0`), image `gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2`, runtime image ID `sha256:50452109e67a5d12439d52fab90083d9d9c0c867f6239d8d4601070ac84fd7c7`. Deployment parallelism was `TP=1`. Profile launch options include `--tensor-parallel-size 1`, `--pipeline-parallel-size 1`, `--max-model-len 2048`, `--max-num-seqs 2`, `--gpu-memory-utilization 0.88`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s ModelScope `lmsys/gpt-oss-20b-bf16` pin `9eb1fede6200`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

The template sets `--max-num-seqs 2`. Client requests above that limit queue, and TTFT includes the wait.

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 540–561 | 128 | 114.77 ms | Unobservable | 156.70 token/s | 118.03 ms | 0.817 s | 0.826 s | 4.084 s |
| 4 | 8 | 544–554 | 128 | 1375.55 ms | Unobservable | 210.85 token/s | 1405.58 ms | 2.125 s | 2.446 s | 4.857 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.
TPOT is unobservable where streaming chunks do not expose reliable per-token arrival intervals. Throughput still uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

TTFT p50 at concurrency 4 was 11.99× the concurrency-1 value. The data does not isolate queueing, first-batch processing, or generation time.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 5/5 at concurrency 1, 8/8 at concurrency 4.
