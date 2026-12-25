# qwen3-reranker-8b

## GPUWorks benchmark results

### 910B (A2) · BF16 (`bf16-sglang-ascend-c4381b0d`) · 910B4 × 1 (32.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `sglang` (image version label `0.5.18`), image `gpuworks/gpuworks-runner:cann9.0-910b-sglang0.5.18-r2`, runtime image ID `sha256:33ddfa68fb06df4676e208dba917cde5f568c64e4baffd197175105c3781bb4f`. Deployment parallelism was `TP=1`. Profile launch options include `--attention-backend ascend`, `--dtype bfloat16`.

The run loaded a shared-storage snapshot. Its weight shards, serving configuration, and tokenizer files matched the SHA-256 values for the template’s Hugging Face `Qwen/Qwen3-Reranker-8B` pin `77d193c791ed`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

Reranking (one query and eight candidates per request)

| Client concurrency | Valid requests | End-to-end latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 0.196 s | 4.992 req/s | 0.200 s | 0.219 s | 1.002 s |
| 4 | 8 | 3.001 s | 1.332 req/s | 3.001 s | 5.597 s | 6.006 s |

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

End-to-end p50 at concurrency 4 was 15.31× the concurrency-1 value. Overall throughput fell by 73.3%. The data does not isolate queueing, first-batch processing, or generation time.
