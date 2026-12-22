# translategemma-27b-it

## NVIDIA Chat

NVIDIA profiles accept standard OpenAI Chat strings or a single text part. Google weights also accept a single image part. Infomaniak weights accept text. The default translation is English to Spanish. Set `source_lang_code` and `target_lang_code` in `chat_template_kwargs` to select the languages.

## GPUWorks benchmark results

### Ampere+ · BF16 (Google) (`bf16-default-vllm-nvidia-general`) · GeForce RTX 3090 × 4 (24.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.30.0`), image `gpuworks/gpuworks-runner:cuda13.0-vllm0.30.0-r4`. Deployment parallelism was `TP=4`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s ModelScope `google/translategemma-27b-it` pin `749380b7771c`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 516–523 | 128 | 455.26 ms | 25.925 ms | 34.18 token/s | 497.85 ms | 3.745 s | 3.823 s | 18.726 s |
| 4 | 8 | 516–524 | 128 | 1479.89 ms | 26.114 ms | 106.17 token/s | 1517.16 ms | 4.811 s | 4.843 s | 9.645 s |

Tests translated randomized English text into Chinese. Each request specified its source and target languages, with streaming capped at 128 output tokens.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 omitted `ignore_eos`, finish reasons length × 5. Concurrency 4 omitted `ignore_eos`, finish reasons length × 8.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 0/5 at concurrency 1, 0/8 at concurrency 4.
