# dots.ocr

## GPUWorks benchmark results

### K100 / BW · BF16 (`bf16-vllm-hygon-93e8818e`) · K100_AI × 1 (64.0 GiB per device) · Image OCR

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.18.1`), image `gpuworks/gpuworks-runner:dtk26.04-vllm0.18.1-r2`, runtime image ID `sha256:0bb4137a1419328ea2c822ff2c7dab0b41f6a720742347f59bdd70e156e028e1`. Deployment parallelism was `TP=1`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s ModelScope `dots-studio/dots.ocr` pin `389f25857aee`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 116 | 18 | 141.98 ms | 6.257 ms | 68.35 token/s | 178.86 ms | 0.263 s | 0.286 s | 1.317 s |
| 4 | 8 | 116 | 18 | 240.04 ms | 6.643 ms | 197.30 token/s | 246.69 ms | 0.362 s | 0.369 s | 0.730 s |

Each request contained a distinct synthetic 384 × 192 receipt. Every output was checked for the number printed in the image.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 omitted `ignore_eos`, finish reasons stop × 5. Concurrency 4 omitted `ignore_eos`, finish reasons stop × 8.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 0/5 at concurrency 1, 0/8 at concurrency 4.
