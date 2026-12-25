# Cosmos3-Super-Image2Video

## GPUWorks benchmark results

### Ampere+ · BF16 (`bf16-vllm-nvidia-general`) · H20-3e × 1 (140.4 GiB per device)

Measurement recorded on 2026-12-09 (UTC+8). Engine `vllm` (image version label `0.30.0`), image `gpuworks/gpuworks-runner:cuda13.0-vllm-omni0.30.0-r4`, runtime image ID `sha256:1228e9bd87fee116a6151708b7f464e9a366050a40e130362a6a89d93478ef52`. Deployment parallelism was `TP=1`.

Weights came from `nv-community/Cosmos3-Super-Image2Video` on ModelScope. The recorded weight revision was `1aeb6a12971b`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1).

Video generation (including polling and artifact retrieval)
Requested resolution `640x360`, Requested video duration (s) `4`.

| Client concurrency | Valid requests | End-to-end latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 3 | 278.623 s | 0.004 req/s | 262.639 s | 282.926 s | 787.920 s |

In the measurement, concurrency 1 submitted 3 and kept 3. All measured requests succeeded. P50 summarizes the small samples shown in the table.
