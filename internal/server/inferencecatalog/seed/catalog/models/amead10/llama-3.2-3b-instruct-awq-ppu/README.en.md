# Llama-3.2-3B-Instruct-AWQ PPU alias

## GPUWorks benchmark results

### PPU · INT4 AWQ (`awq-vllm-ppu-df494d49`) · PPU-ZW810E × 1 (96.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.23.0`), image `gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2`, runtime image ID `sha256:50452109e67a5d12439d52fab90083d9d9c0c867f6239d8d4601070ac84fd7c7`. Deployment parallelism was `TP=1`. Profile launch options include `--tensor-parallel-size 1`, `--pipeline-parallel-size 1`, `--max-model-len 4096`, `--max-num-seqs 8`, `--gpu-memory-utilization 0.88`, `--dtype float16`, `--quantization awq`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s Hugging Face `AMead10/Llama-3.2-3B-Instruct-AWQ` pin `df494d4903f0`. Requests went through the GPUWorks gateway. One warm-up request preceded measurement. C4 ran after C1 and reused its runtime state without a separate warm-up.

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 532–548 | 128 | 66.02 ms | 11.666 ms | 82.50 token/s | 124.27 ms | 1.551 s | 1.562 s | 7.758 s |
| 4 | 8 | 521–546 | 128 | 120.79 ms | 13.266 ms | 281.19 token/s | 156.97 ms | 1.811 s | 1.829 s | 3.642 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. TPOT exclusions (excluded/measured) were 0/5 at concurrency 1, 0/8 at concurrency 4.
