# LongCat-Image-Edit

## GPUWorks benchmark results

### Ampere+ · BF16 (`bf16-vllm-nvidia-general`) · H20-3e × 1 (140.4 GiB per device)

Measurement recorded on 2026-12-10 (UTC+8). Engine `vllm` (image version label `0.30.0`), image `gpuworks/gpuworks-runner:cuda13.0-vllm-omni0.30.0-r4`, runtime image ID `sha256:1228e9bd87fee116a6151708b7f464e9a366050a40e130362a6a89d93478ef52`. Deployment parallelism was `TP=1`.

Weights came from `meituan-longcat/LongCat-Image-Edit` on ModelScope. The recorded weight revision was `993fe75d9c92`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1).

Image editing (one 384 × 384 reference image per request)
Requested resolution `1024x1024`.
Observed output resolution `1024x1024`.

| Client concurrency | Valid requests | End-to-end latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 3 | 35.359 s | 0.028 req/s | 35.350 s | 35.507 s | 106.064 s |

In the measurement, concurrency 1 submitted 3 and kept 3. All measured requests succeeded. P50 summarizes the small samples shown in the table.

A separate attempt with the same profile on 2 GeForce RTX 3090 GPUs (23.56 GiB each) ran out of GPU memory during diffusion model initialization.
