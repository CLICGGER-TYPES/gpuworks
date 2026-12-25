# BAAI/bge-reranker-v2-m3 PPU alias

## GPUWorks benchmark results

### PPU · BF16 (`bf16-vllm-ppu-953dc6f6-alias`) · PPU-ZW810E × 1 (96.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.23.0`), image `gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2`, runtime image ID `sha256:50452109e67a5d12439d52fab90083d9d9c0c867f6239d8d4601070ac84fd7c7`. Deployment parallelism was `TP=1`. Profile launch options include `--tensor-parallel-size 1`, `--max-model-len 512`, `--gpu-memory-utilization 0.90`, `--enforce-eager`.

Weights came from `BAAI/bge-reranker-v2-m3` on ModelScope. The recorded weight revision was `e099d4b9cdbd`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

Reranking (one query and eight candidates per request)

| Client concurrency | Valid requests | End-to-end latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 0.051 s | 0.970 req/s | 1.030 s | 4.947 s | 5.154 s |
| 4 | 8 | 0.058 s | 65.135 req/s | 0.058 s | 0.065 s | 0.123 s |

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.

Concurrency-1 throughput used the full 5.154 s wall-time window. 1/5 samples exceeded 1.5 times the median by at least a 50 ms difference from the median. The maximum was 4.947 s. A rate estimated from p50 latency does not describe the full window.
