# qwen2-audio-7b-instruct

## GPUWorks benchmark results

### K100 / BW · BF16 (`bf16-vllm-hygon-cf217d0d`) · K100_AI × 1 (64.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.21.0`), image `gpuworks/gpuworks-runner:dtk26.04-vllm0.21.0-r4`, runtime image ID `sha256:615cf5a56b94a5c38a39bba8e950544cc4f0a4531795c529a99e66bc59fc3cfb`. Deployment parallelism was `TP=1`. Profile launch options include `--dtype bfloat16`, `--attention-backend TRITON_ATTN`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s ModelScope `Qwen/Qwen2-Audio-7B-Instruct` pin `96cacd1ebda5`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 528–540 | 128 | 142.54 ms | 20.135 ms | 45.97 token/s | 495.42 ms | 2.784 s | 3.045 s | 13.921 s |
| 4 | 8 | 519–534 | 128 | 401.95 ms | 27.088 ms | 133.03 token/s | 423.44 ms | 3.839 s | 3.851 s | 7.698 s |

The test used randomized fixed-length text and streaming responses with a 128-token output cap. Output throughput uses the full batch elapsed time.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 `ignore_eos=true`, finish reasons length × 5. Concurrency 4 `ignore_eos=true`, finish reasons length × 8.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 0/5 at concurrency 1, 1/8 at concurrency 4.
