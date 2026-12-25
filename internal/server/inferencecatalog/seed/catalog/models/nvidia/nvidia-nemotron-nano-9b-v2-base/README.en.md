# NVIDIA-Nemotron-Nano-9B-v2-Base

## GPUWorks benchmark results

### Ampere+ · BF16 (`bf16-base-vllm-nvidia-general`) · GeForce RTX 3090 × 2 (24.0 GiB per device)

Measurement recorded on 2026-12-08 (UTC+8). Engine `vllm` (image version label `0.30.0`), image `gpuworks/gpuworks-runner:cuda13.0-vllm0.30.0-r4`. Deployment parallelism was `TP=2`.

Weights came from `nv-community/NVIDIA-Nemotron-Nano-9B-v2-Base` on ModelScope. The recorded weight revision was `e54542396305`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1, 4 at concurrency 4).

Text completion (128-token output cap)

| Client concurrency | Valid requests | End-to-end latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 5 | 1.657 s | 0.571 req/s | 1.751 s | 2.129 s | 8.758 s |
| 4 | 8 | 1.864 s | 2.139 req/s | 1.863 s | 1.872 s | 3.741 s |

In the measurement, concurrency 1 submitted 5 and kept 5, concurrency 4 submitted 8 and kept 8. All measured requests succeeded. P50 summarizes the small samples shown in the table.
