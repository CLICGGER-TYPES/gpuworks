# stable-diffusion-3.5-large-turbo

## GPUWorks benchmark results

### PPU · BF16 (`bf16-vllm-ppu-ec07796f`) · PPU-ZW810E × 1 (96.0 GiB per device)

Measurement recorded on 2026-12-10 (UTC+8). Engine `vllm` (image version label `0.23.0`), image `gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2`, runtime image ID `sha256:50452109e67a5d12439d52fab90083d9d9c0c867f6239d8d4601070ac84fd7c7`. Deployment parallelism was `TP=1`.

Weights came from `stabilityai/stable-diffusion-3.5-large-turbo` on ModelScope. The recorded weight revision was `6bc64bb4e792`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1).

Text-to-image (one image per request)
Requested resolution `1024x1024`.
Observed output resolution `1024x1024`.

| Client concurrency | Valid requests | End-to-end latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 3 | 9.647 s | 0.104 req/s | 9.630 s | 9.693 s | 28.892 s |

In the measurement, concurrency 1 submitted 3 and kept 3. All measured requests succeeded. P50 summarizes the small samples shown in the table.
