# translategemma-4b-it

## NVIDIA Chat

The NVIDIA profile accepts standard OpenAI Chat strings or one text or image part. It translates English to Spanish by default. Set `source_lang_code` and `target_lang_code` in `chat_template_kwargs` to select the languages.

## GPUWorks benchmark results

### Ampere+ · BF16 (`bf16-small-4b-vllm-nvidia-general`) · GeForce RTX 3090 × 1 (24.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.30.0`), image `gpuworks/gpuworks-runner:cuda13.0-vllm0.30.0-r4`, runtime image ID `sha256:cc8079ab991e3bb69602efcbb7c716b4ead4956d7f70c2c089f929aa59f8a73f`. Deployment parallelism was `TP=1`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s ModelScope `google/translategemma-4b-it` pin `109136e16642`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

| Client concurrency | Valid requests | Input tokens/request | Output tokens/request | TTFT p50 | TPOT p50 | End-to-end output throughput | TTFT max | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 517–521 | 128 | 93.99 ms | 11.263 ms | 83.66 token/s | 100.03 ms | 1.530 s | 1.545 s | 7.650 s |
| 4 | 8 | 513–525 | 128 | 251.25 ms | 11.418 ms | 299.13 token/s | 263.91 ms | 1.709 s | 1.719 s | 3.423 s |

Tests translated randomized English text into Chinese. Each request specified its source and target languages, with streaming capped at 128 output tokens.

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Input and output token counts are from server `usage`, with an output budget of 128 tokens per request. TTFT measures request submission to the first stream event containing reasoning or answer content. Concurrency 1 omitted `ignore_eos`, finish reasons length × 5. Concurrency 4 omitted `ignore_eos`, finish reasons length × 8.

Per-request TPOT is (last output event time - first output event time) / (server `usage.completion_tokens` - 1). P50 is the median across observable requests. Samples without an output token count, with fewer than two output tokens, or with no positive interval between the first and last output events are excluded. Samples are also excluded if fewer than two stream events carry output, or if the event count falls below the output token count after allowing for the unstreamed stop token. TPOT exclusions (excluded/measured) were 0/5 at concurrency 1, 0/8 at concurrency 4.
