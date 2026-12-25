# Cosmos3-Nano

## GPUWorks benchmark results

### Ampere+ · BF16 (`bf16-vllm-nvidia-general`) · GeForce RTX 3090 × 2 (24.0 GiB per device)

Measurement recorded on 2026-12-10 (UTC+8). Engine `vllm` (image version label `0.30.0`), image `gpuworks/gpuworks-runner:cuda13.0-vllm-omni0.30.0-r4`, runtime image ID `sha256:1228e9bd87fee116a6151708b7f464e9a366050a40e130362a6a89d93478ef52`. Deployment parallelism was `TP=2`.

Weights came from `nv-community/Cosmos3-Nano` on ModelScope. The recorded weight revision was `6bc1e6749a1e`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1).

Synchronous video generation
Requested resolution `640x360`, Requested video duration (s) `2`, Frames per second `8`, Frames `16`.

| Client concurrency | Valid requests | End-to-end latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 3 | 12.395 s | 0.081 req/s | 12.404 s | 12.423 s | 37.214 s |

In the measurement, concurrency 1 submitted 3 and kept 3. All measured requests succeeded. P50 summarizes the small samples shown in the table.

The workload lists the request parameters. The encoder logged 640 × 352 output, with 17 frames at 8 fps.
