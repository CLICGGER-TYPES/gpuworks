# Whisper Large v3

## GPUWorks benchmark results

### Ampere+ · BF16 (`bf16-vllm-nvidia-general`) · GeForce RTX 3090 × 2 (24.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.30.0`), image `gpuworks/gpuworks-runner:cuda13.0-vllm0.30.0-r4`. Deployment parallelism was `TP=2`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s Hugging Face `openai/whisper-large-v3` pin `06f233fe06e7`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

Transcription (mono WAV with synthetic speech)
Audio duration (s) `9.267`.

| Client concurrency | Valid requests | End-to-end latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 0.642 s | 1.492 req/s | 0.669 s | 0.843 s | 3.350 s |
| 4 | 8 | 1.170 s | 3.323 req/s | 1.177 s | 1.236 s | 2.408 s |

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.
