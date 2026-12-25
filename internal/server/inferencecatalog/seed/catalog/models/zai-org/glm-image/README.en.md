# GLM-Image

## GPUWorks benchmark results

### Ampere+ · BF16 (`bf16-vllm-nvidia-general`) · GeForce RTX 3090 × 4 (24.0 GiB per device)

Measurement recorded on 2026-12-10 (UTC+8). Engine `vllm` (image version label `0.30.0`), image `gpuworks/gpuworks-runner:cuda13.0-vllm-omni0.30.0-r4`, runtime image ID `sha256:1228e9bd87fee116a6151708b7f464e9a366050a40e130362a6a89d93478ef52`.

Weights came from `ZhipuAI/GLM-Image` on ModelScope. The recorded weight revision was `94f178584c8f`. Requests went through the GPUWorks gateway. A successful probe preceded the per-point warm-ups (1 at concurrency 1).

Text-to-image (one image per request)
Requested resolution `1024x1024`.
Observed output resolution `1024x1024`.

| Client concurrency | Valid requests | End-to-end latency p50 | End-to-end throughput | Mean end-to-end latency | Max end-to-end latency | Batch wall time |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 3 | 80.549 s | 0.012 req/s | 80.567 s | 80.622 s | 241.705 s |

In the measurement, concurrency 1 submitted 3 and kept 3. All measured requests succeeded. P50 summarizes the small samples shown in the table.

The measured instance used the additional launch option `--stage-overrides '{"0":{"devices":"0,1","tensor_parallel_size":2,"max_model_len":65536},"1":{"devices":"2,3","tensor_parallel_size":2}}'`.
