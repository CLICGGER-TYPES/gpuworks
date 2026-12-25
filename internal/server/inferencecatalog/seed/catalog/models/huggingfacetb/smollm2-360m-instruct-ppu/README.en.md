# HuggingFaceTB/SmolLM2-360M-Instruct PPU alias

## GPUWorks benchmark results

### PPU · BF16 (`bf16-vllm-ppu-a10cc151-alias`) · PPU-ZW810E × 1 (96.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.23.0`), image `gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2`, runtime image ID `sha256:50452109e67a5d12439d52fab90083d9d9c0c867f6239d8d4601070ac84fd7c7`. Deployment parallelism was `TP=1`. Profile launch options include `--tensor-parallel-size 1`, `--max-model-len 512`, `--max-num-seqs 1`, `--gpu-memory-utilization 0.88`, `--enforce-eager`.

Weights came from `HuggingFaceTB/SmolLM2-360M-Instruct` on ModelScope. The recorded weight revision was `41afc025e05a`. Requests went through the GPUWorks gateway. One warm-up request preceded measurement. C4 ran after C1 and reused its runtime state without a separate warm-up.

The template sets `--max-num-seqs 1`. Client requests above that limit queue, and TTFT includes the wait.

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 203–205 | 128 | 51.56 ms | 11.175 ms | 86.12 token/s | 54.69 ms | 1.486 s | 1.582 s | 7.431 s |
| 4 | 8 | 201–207 | 128 | 4221.46 ms | 11.003 ms | 89.70 token/s | 4373.41 ms | 4.633 s | 5.779 s | 11.415 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

TTFT p50 at concurrency 4 was 81.88× the concurrency-1 value. The data does not isolate queueing, first-batch processing, or generation time.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. TPOT exclusions (excluded/measured) were 0/5 at concurrency 1, 0/8 at concurrency 4.

Model weights, serving configuration, and tokenizer files in the measured snapshot matched the SHA-256 values of the template pin `a10cc1512eab` on Hugging Face.
